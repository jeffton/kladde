package main

import (
	"bytes"
	"encoding/json"
	"html"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var checklistParser = goldmark.New(goldmark.WithExtensions(extension.Strikethrough)).Parser()

type checklistRow struct {
	Kind     string
	Text     string
	Position int
}

func (r checklistRow) MarshalJSON() ([]byte, error) {
	return json.Marshal([3]any{r.Kind, r.Text, r.Position})
}

func checklistRows(source []byte) []checklistRow {
	doc := checklistParser.Parse(text.NewReader(source))
	var rows []checklistRow
	ordinals := make(map[*ast.List]int)
	add := func(kind, value string, pos int) {
		for _, line := range strings.Split(value, "\n") {
			line = strings.TrimSpace(line)
			for len(line) > 0 || kind == "todo" || kind == "done" {
				end := len(line)
				if end > 1024 {
					end = 1024
					for !utf8.RuneStart(line[end]) {
						end--
					}
					if space := strings.LastIndexByte(line[:end], ' '); space > 0 {
						end = space
					}
				}
				rows = append(rows, checklistRow{kind, line[:end], pos})
				line = strings.TrimSpace(line[end:])
				kind, pos = "text", 0
			}
		}
	}
	ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n.(type) {
		case *ast.Heading:
			add("heading", checklistText(n, source), 0)
		case *ast.Paragraph, *ast.TextBlock:
			value := checklistText(n, source)
			kind, pos := "text", 0
			if item, ok := n.Parent().(*ast.ListItem); ok && item.FirstChild() == n {
				list := item.Parent().(*ast.List)
				if list.IsOrdered() {
					value = strconv.Itoa(list.Start+ordinals[list]) + ". " + value
					ordinals[list]++
				} else if mark := checklistMarker(n, source); mark > 0 {
					pos, kind = mark, "todo"
					if source[mark] != ' ' {
						kind = "done"
					}
					if _, reference := n.FirstChild().(*ast.Link); reference {
						value = strings.TrimPrefix(value, string(source[mark]))
					} else {
						value = strings.TrimPrefix(value, string(source[mark-1:mark+2]))
					}
				} else {
					kind = "bullet"
				}
			}
			add(kind, value, pos)
		case *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock:
			add("text", string(n.Lines().Value(source)), 0)
		default:
			return ast.WalkContinue, nil
		}
		return ast.WalkSkipChildren, nil
	})
	return rows
}

func checklistMarker(n ast.Node, source []byte) int {
	seg := n.Lines().At(0)
	raw := source[seg.Start:seg.Stop]
	if len(raw) < 3 || raw[0] != '[' || raw[2] != ']' || !bytes.ContainsAny(raw[1:2], " xX") || (len(raw) > 3 && !util.IsSpace(raw[3])) {
		return 0
	}
	return seg.Start + 1
}

func checklistText(n ast.Node, source []byte) string {
	var out strings.Builder
	ast.Walk(n, func(child ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch c := child.(type) {
			case *ast.Text:
				value := c.Value(source)
				if c.IsRaw() || c.Parent().Kind() == ast.KindCodeSpan {
					out.Write(value)
				} else {
					out.WriteString(html.UnescapeString(string(util.UnescapePunctuations(value))))
				}
				if c.HardLineBreak() || c.SoftLineBreak() {
					out.WriteByte('\n')
				}
			case *ast.AutoLink:
				out.Write(c.Label(source))
			case *ast.String:
				out.Write(c.Value)
			}
		}
		return ast.WalkContinue, nil
	})
	return out.String()
}
