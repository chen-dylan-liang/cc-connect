package slack

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/slack-go/slack"
)

const (
	latexRenderTimeout   = 8 * time.Second
	latexMaxBlocksPerMsg = 12
)

// reLatexUnsafeCommand blocks TeX primitives that could touch the filesystem,
// run shell commands, load arbitrary packages, or alter catcodes. Uses a TeX
// letter boundary ([^a-zA-Z]|$) because digits terminate TeX control words
// (e.g. \catcode0=12).
var reLatexUnsafeCommand = regexp.MustCompile(`(?i)\\(?:write18|immediate|input|include|openin|openout|read|catcode|csname|endcsname|special|usepackage|documentclass|directlua|shellescape|pdffile|filecontents)(?:[^a-zA-Z]|$)`)

var reOuterLatexEnv = regexp.MustCompile(`(?s)^\s*\\begin\{(equation\*?|align\*?|gather\*?|multline\*?)\}(.*?)\\end\{(equation\*?|align\*?|gather\*?|multline\*?)\}\s*$`)

// latexToolPaths resolves the local latex and dvipng binaries, checking both
// PATH and macOS MacTeX's standard /Library/TeX/texbin directory (which
// launchd services may not inherit).
func latexToolPaths() (latexBin, dvipngBin string, ok bool) {
	find := func(name string) string {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		for _, dir := range []string{"/Library/TeX/texbin", "/usr/texbin", "/opt/homebrew/bin", "/usr/local/bin"} {
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
		return ""
	}
	latexBin = find("latex")
	dvipngBin = find("dvipng")
	return latexBin, dvipngBin, latexBin != "" && dvipngBin != ""
}

// buildEquationSheetTex builds a standalone dark-mode-ready TeX document that
// numbers each extracted display block (1..N) to match *(Eq. 1)*..*(Eq. N)*
// in the accompanying Slack message.
func buildEquationSheetTex(blocks []string) (string, error) {
	if len(blocks) == 0 {
		return "", fmt.Errorf("no equation blocks")
	}
	if len(blocks) > latexMaxBlocksPerMsg {
		blocks = blocks[:latexMaxBlocksPerMsg]
	}

	var body strings.Builder
	for i, raw := range blocks {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if reLatexUnsafeCommand.MatchString(trimmed) {
			return "", fmt.Errorf("equation %d rejected: disallowed TeX command", i+1)
		}
		body.WriteString(wrapNumberedEquation(trimmed))
		body.WriteByte('\n')
	}
	if body.Len() == 0 {
		return "", fmt.Errorf("empty equation blocks")
	}

	var doc strings.Builder
	doc.WriteString(`\documentclass[12pt]{article}` + "\n")
	doc.WriteString(`\usepackage{amsmath,amssymb,bm}` + "\n")
	doc.WriteString(`\usepackage[active,tightpage]{preview}` + "\n")
	doc.WriteString(`\setlength\PreviewBorder{16pt}` + "\n")
	doc.WriteString(`\begin{document}` + "\n")
	doc.WriteString(`\begin{preview}` + "\n")
	doc.WriteString(`\begin{minipage}{15cm}` + "\n")
	doc.WriteString(body.String())
	doc.WriteString(`\end{minipage}` + "\n")
	doc.WriteString(`\end{preview}` + "\n")
	doc.WriteString(`\end{document}` + "\n")
	return doc.String(), nil
}

// wrapNumberedEquation normalizes an extracted display block into a single
// numbered \begin{equation}...\end{equation} environment so equation numbers
// match *(Eq. 1)*, *(Eq. 2)* in the Slack prose 1-to-1.
func wrapNumberedEquation(expr string) string {
	if m := reOuterLatexEnv.FindStringSubmatch(expr); len(m) == 4 && m[1] == m[3] {
		env := strings.TrimSuffix(m[1], "*")
		inner := strings.TrimSpace(m[2])
		switch env {
		case "align", "multline":
			return "\\begin{equation}\n\\begin{aligned}\n" + inner + "\n\\end{aligned}\n\\end{equation}"
		case "gather":
			return "\\begin{equation}\n\\begin{gathered}\n" + inner + "\n\\end{gathered}\n\\end{equation}"
		default:
			return "\\begin{equation}\n" + inner + "\n\\end{equation}"
		}
	}
	return "\\begin{equation}\n" + expr + "\n\\end{equation}"
}

// renderLatexBlocksPNG compiles blocks into a single Retina PNG styled for
// Slack dark mode (#1A1D21 background, #E8EAED foreground) via local latex +
// dvipng with -no-shell-escape and a strict timeout.
func renderLatexBlocksPNG(ctx context.Context, blocks []string) ([]byte, error) {
	latexBin, dvipngBin, ok := latexToolPaths()
	if !ok {
		return nil, fmt.Errorf("latex/dvipng not installed")
	}
	texSrc, err := buildEquationSheetTex(blocks)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "cc-latex-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	texPath := filepath.Join(tmpDir, "eq.tex")
	dviPath := filepath.Join(tmpDir, "eq.dvi")
	pngPath := filepath.Join(tmpDir, "eq.png")
	if err := os.WriteFile(texPath, []byte(texSrc), 0o600); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, latexRenderTimeout)
	defer cancel()

	cmdLatex := exec.CommandContext(runCtx, latexBin,
		"-interaction=nonstopmode",
		"-halt-on-error",
		"-no-shell-escape",
		"-output-directory", tmpDir,
		texPath,
	)
	if out, err := cmdLatex.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("latex failed: %w (%s)", err, tailString(string(out), 240))
	}

	cmdPNG := exec.CommandContext(runCtx, dvipngBin,
		"-D", "220",
		"-T", "tight",
		"-bg", "rgb 0.102 0.114 0.129",
		"-fg", "rgb 0.910 0.918 0.929",
		"-o", pngPath,
		dviPath,
	)
	if out, err := cmdPNG.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("dvipng failed: %w (%s)", err, tailString(string(out), 240))
	}

	return os.ReadFile(pngPath)
}

func tailString(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

// prepareSlackMathMessage converts raw Markdown to Slack mrkdwn. When
// render_latex_images is enabled and display equations are present, it renders
// them into a single dark-mode numbered equation card PNG and replaces each
// block with *(Eq. N)*; on any render failure it falls back cleanly to inline
// Unicode math so nothing is ever lost.
func (p *Platform) prepareSlackMathMessage(ctx context.Context, rawMD string) (string, []byte) {
	if p == nil || !p.renderLatexImages {
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	rewritten, blocks := core.ExtractDisplayMath(rawMD)
	if len(blocks) == 0 {
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	if len(blocks) > latexMaxBlocksPerMsg {
		// Too many blocks for one crisp sheet: fall back to Unicode text.
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	renderer := p.latexRenderer
	if renderer == nil {
		renderer = renderLatexBlocksPNG
	}
	pngData, err := renderer(ctx, blocks)
	if err != nil || len(pngData) == 0 {
		slog.Debug("slack: latex PNG render skipped, using Unicode fallback", "blocks", len(blocks), "error", err)
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	return core.MarkdownToSlackMrkdwn(rewritten), pngData
}

// uploadEquationSheet uploads the rendered dark-mode equation card into the
// same Slack thread. Errors are logged without failing the already-sent reply.
func (p *Platform) uploadEquationSheet(ctx context.Context, rc replyContext, pngData []byte) {
	if p == nil || p.client == nil || len(pngData) == 0 {
		return
	}
	_, err := p.client.UploadFileV2Context(ctx, slack.UploadFileV2Parameters{
		Reader:          bytes.NewReader(pngData),
		FileSize:        len(pngData),
		Filename:        "equations.png",
		Title:           "Equations",
		Channel:         rc.channel,
		ThreadTimestamp: rc.timestamp,
	})
	if err != nil {
		if strings.Contains(err.Error(), "missing_scope") {
			slog.Warn("slack: rendered LaTeX equations but upload failed (add files:write Bot Token Scope)",
				"channel", rc.channel, "error", err)
			return
		}
		slog.Warn("slack: failed to upload rendered LaTeX equations", "channel", rc.channel, "error", err)
	}
}
