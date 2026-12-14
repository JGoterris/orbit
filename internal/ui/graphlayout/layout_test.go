package graphlayout

import (
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/graph"
)

func TestLayoutGraphAndPaintMultiLevelWithDummiesAndIsolated(t *testing.T) {
	deps := graph.DepMap{
		Names: []string{"db", "cache", "api", "web", "cron"},
		Deps: map[string][]string{
			"db":    nil,
			"cache": nil,
			"api":   {"db", "cache"},
			"web":   {"api", "db"}, // db -> web spans two levels (dummy node)
			"cron":  nil,           // isolated node
		},
	}
	l := LayoutGraph(deps, deps.Names)
	if l.Width <= 0 || l.Height <= 0 || len(l.Boxes) != 5 {
		t.Fatalf("layout = %+v", l)
	}
	byName := map[string]NodeBox{}
	for _, b := range l.Boxes {
		byName[b.Name] = b
	}
	if !(byName["db"].Col < byName["api"].Col && byName["api"].Col < byName["web"].Col) {
		t.Fatalf("columns out of order: db=%d api=%d web=%d", byName["db"].Col, byName["api"].Col, byName["web"].Col)
	}
	if !(byName["db"].X < byName["api"].X && byName["api"].X < byName["web"].X) {
		t.Fatalf("X coordinates out of order: db=%d api=%d web=%d", byName["db"].X, byName["api"].X, byName["web"].X)
	}

	grid := Paint(l, PaintOptions{
		Text:        "#ffffff",
		DefaultEdge: "#666666",
		EdgeColor: func(edge string) string {
			dep, dependent, ok := SplitEdgeKey(edge)
			if ok && dep == "db" && dependent == "api" {
				return "#00ff00"
			}
			return ""
		},
		Node: func(name string) NodeStyle {
			return NodeStyle{
				Icon:          "●",
				IconColor:     "#00ff00",
				Title:         name,
				Subtitle:      "running",
				SubtitleColor: "#00ff00",
				Border:        "#888888",
				Selected:      name == "api",
			}
		},
	})
	rendered := GridString(grid)
	for _, want := range []string{"db", "cache", "api", "web", "cron", "▶", "╔", "╗", "╭", "╮", "├", "╟"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered graph missing %q:\n%s", want, rendered)
		}
	}
}

func TestEdgeKeyRoundTripsSpecialCharacters(t *testing.T) {
	k := EdgeKey("a>b", "c>d")
	dep, dependent, ok := SplitEdgeKey(k)
	if !ok || dep != "a>b" || dependent != "c>d" {
		t.Fatalf("SplitEdgeKey(%q) = (%q, %q, %v)", k, dep, dependent, ok)
	}
}

func TestPaintWideCharactersInTitle(t *testing.T) {
	deps := graph.DepMap{Names: []string{"日本語"}, Deps: map[string][]string{"日本語": nil}}
	l := LayoutGraph(deps, nil)
	grid := Paint(l, PaintOptions{
		Text: "#fff",
		Node: func(name string) NodeStyle {
			return NodeStyle{Icon: "●", Title: name, Subtitle: "ok", Border: "#888"}
		},
	})
	if out := GridString(grid); !strings.Contains(out, "日本語") {
		t.Fatalf("wide title missing from rendered grid:\n%s", out)
	}
}
