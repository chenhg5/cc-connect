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
	latexMaxBlocksPerMsg = 20
	latexEqsPerSheet     = 4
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

// buildEquationSheetTex builds a standalone dark-mode-ready TeX document for a
// slice of display equations starting at 1-based equation number startNum, so
// multi-sheet renders keep continuous numbering matching *(Eq. 1)*..*(Eq. N)*.
func buildEquationSheetTex(blocks []string, startNum int) (string, error) {
	if len(blocks) == 0 {
		return "", fmt.Errorf("no equation blocks")
	}
	if startNum < 1 {
		startNum = 1
	}

	var body strings.Builder
	for i, raw := range blocks {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if reLatexUnsafeCommand.MatchString(trimmed) {
			return "", fmt.Errorf("equation %d rejected: disallowed TeX command", startNum+i)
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
	doc.WriteString(`\setlength\PreviewBorder{22pt}` + "\n")
	doc.WriteString(`\begin{document}` + "\n")
	doc.WriteString(`\begin{preview}` + "\n")
	doc.WriteString(`\begin{minipage}{18cm}` + "\n")
	if startNum > 1 {
		fmt.Fprintf(&doc, "\\setcounter{equation}{%d}\n", startNum-1)
	}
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

// renderLatexBlocksPNG compiles blocks into one or more wide landscape Retina
// PNG sheets (up to latexEqsPerSheet equations each, continuously numbered) so
// Slack displays them full-width instead of shrinking a tall vertical strip.
func renderLatexBlocksPNG(ctx context.Context, blocks []string) ([][]byte, error) {
	latexBin, dvipngBin, ok := latexToolPaths()
	if !ok {
		return nil, fmt.Errorf("latex/dvipng not installed")
	}
	var sheets [][]byte
	for start := 0; start < len(blocks); start += latexEqsPerSheet {
		end := start + latexEqsPerSheet
		if end > len(blocks) {
			end = len(blocks)
		}
		pngData, err := renderSingleLatexSheetPNG(ctx, latexBin, dvipngBin, blocks[start:end], start+1)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, pngData)
	}
	return sheets, nil
}

func renderSingleLatexSheetPNG(ctx context.Context, latexBin, dvipngBin string, blocks []string, startNum int) ([]byte, error) {
	texSrc, err := buildEquationSheetTex(blocks, startNum)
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
		"-D", "240",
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
// them into wide dark-mode numbered equation card PNG sheet(s) (<=4 equations
// per sheet) and keeps each equation's LaTeX source alongside *(Eq. N)* in a
// code chip/block; on any render failure it falls back cleanly to Unicode math.
func (p *Platform) prepareSlackMathMessage(ctx context.Context, rawMD string) (string, [][]byte) {
	if p == nil || !p.renderLatexImages {
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	rewritten, blocks := core.ExtractDisplayMath(rawMD)
	if len(blocks) == 0 {
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	if len(blocks) > latexMaxBlocksPerMsg {
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	renderer := p.latexRenderer
	if renderer == nil {
		renderer = renderLatexBlocksPNG
	}
	sheets, err := renderer(ctx, blocks)
	if err != nil || len(sheets) == 0 {
		slog.Debug("slack: latex PNG render skipped, using Unicode fallback", "blocks", len(blocks), "error", err)
		return core.MarkdownToSlackMrkdwn(rawMD), nil
	}
	return core.MarkdownToSlackMrkdwn(rewritten), sheets
}

// uploadEquationSheet uploads the rendered dark-mode equation card sheet(s)
// into the same Slack thread. Errors are logged without failing the reply.
func (p *Platform) uploadEquationSheet(ctx context.Context, rc replyContext, sheets [][]byte) {
	if p == nil || p.client == nil || len(sheets) == 0 {
		return
	}
	for i, pngData := range sheets {
		if len(pngData) == 0 {
			continue
		}
		filename := "equations.png"
		title := "Equations"
		if len(sheets) > 1 {
			filename = fmt.Sprintf("equations-%d.png", i+1)
			title = fmt.Sprintf("Equations (%d/%d)", i+1, len(sheets))
		}
		_, err := p.client.UploadFileV2Context(ctx, slack.UploadFileV2Parameters{
			Reader:          bytes.NewReader(pngData),
			FileSize:        len(pngData),
			Filename:        filename,
			Title:           title,
			Channel:         rc.channel,
			ThreadTimestamp: rc.timestamp,
		})
		if err != nil {
			if strings.Contains(err.Error(), "missing_scope") {
				slog.Warn("slack: rendered LaTeX equations but upload failed (add files:write Bot Token Scope)",
					"channel", rc.channel, "error", err)
				return
			}
			slog.Warn("slack: failed to upload rendered LaTeX equations", "channel", rc.channel, "sheet", i+1, "error", err)
		}
	}
}
