package wecom

import (
	"fmt"
	"slices"
	"strings"
)

// splitProactiveMarkdown keeps each table page independently renderable. Plain
// text still goes through the same UTF-8 splitter as other WeCom messages.
func splitProactiveMarkdown(text string, limit int) []string {
	if limit <= 0 || len(text) <= limit || !strings.Contains(text, "|") {
		return splitByBytes(text, limit)
	}
	var pages []string
	var page strings.Builder
	flush := func() {
		if page.Len() > 0 {
			pages = append(pages, page.String())
			page.Reset()
		}
	}
	plain := func(s string) {
		if s == "" {
			return
		}
		if page.Len()+len(s) <= limit {
			page.WriteString(s)
			return
		}
		flush()
		parts := splitByBytes(s, limit)
		pages = append(pages, parts[:len(parts)-1]...)
		page.WriteString(parts[len(parts)-1])
	}
	lines := strings.SplitAfter(text, "\n")
	var fence byte
	var width int
	start := 0
	for i := 0; i+2 < len(lines); {
		line := strings.TrimSpace(lines[i])
		if c, n, ok := wsFenceRun(line); ok {
			if width == 0 && !strings.ContainsRune(line[n:], rune(c)) {
				fence, width = c, n
			} else if width > 0 && c == fence && n >= width && strings.TrimSpace(line[n:]) == "" {
				width = 0
			}
			i++
			continue
		}
		if width > 0 || !strings.Contains(lines[i+1], "-") {
			i++
			continue
		}
		names := tableRowCells(lines[i])
		if len(names) == 0 || !tableDivider(lines[i+1], len(names)) || len(tableRowCells(lines[i+2])) == 0 {
			i++
			continue
		}
		plain(strings.Join(lines[start:i], ""))
		header := lines[i] + lines[i+1]
		i += 2
		needHeader := true
		for i < len(lines) {
			cells := tableRowCells(lines[i])
			if len(cells) == 0 {
				break
			}
			row := lines[i]
			i++
			if len(header)+len(row) > limit {
				// No page can hold this row with its header. Label the values instead
				// of splitting the Markdown row or retrying already emitted rows.
				flush()
				plain(tableRowList(names, cells))
				needHeader = true
				continue
			}
			if needHeader {
				if page.Len()+len(header)+len(row) > limit {
					flush()
				}
				page.WriteString(header)
				needHeader = false
			} else if page.Len()+len(row) > limit {
				flush()
				page.WriteString(header)
			}
			page.WriteString(row)
		}
		start = i
	}
	if start == 0 {
		return splitByBytes(text, limit)
	}
	plain(strings.Join(lines[start:], ""))
	flush()
	// A blank separator between full pages cannot be sent by itself.
	return slices.DeleteFunc(pages, func(s string) bool { return strings.TrimSpace(s) == "" })
}

func tableRowList(names, cells []string) string {
	var fields strings.Builder
	for index, value := range cells {
		if index < len(names) && names[index] != "" {
			fmt.Fprintf(&fields, "- %s: %s\n", names[index], value)
		} else {
			fmt.Fprintf(&fields, "- [%d] %s\n", index+1, value)
		}
	}
	return fields.String()
}

func tableDivider(line string, columns int) bool {
	cells := tableRowCells(line)
	if len(cells) != columns {
		return false
	}
	for _, cell := range cells {
		dashes := strings.TrimSuffix(strings.TrimPrefix(cell, ":"), ":")
		if dashes == "" || strings.Trim(dashes, "-") != "" {
			return false
		}
	}
	return true
}

// Ignore escaped pipes and pipes inside inline code. Keep empty columns and
// the original cell text for the oversized-row fallback.
func tableRowCells(line string) []string {
	s := strings.TrimSpace(line)
	if !strings.Contains(s, "|") {
		return nil
	}
	var cells []string
	start, code := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if code == 0 {
				i++
			}
		case '`':
			n := 1
			for i+n < len(s) && s[i+n] == '`' {
				n++
			}
			if code == 0 {
				code = n
			} else if n == code {
				code = 0
			}
			i += n - 1
		case '|':
			if code != 0 {
				continue
			}
			if i > 0 {
				cells = append(cells, strings.TrimSpace(s[start:i]))
			}
			start = i + 1
		}
	}
	if start == 0 {
		return nil
	}
	if start < len(s) {
		cells = append(cells, strings.TrimSpace(s[start:]))
	}
	return cells
}
