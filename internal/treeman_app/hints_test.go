package treeman_app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

type commandNode struct {
	children map[string]*commandNode
}

func newCommandNode() *commandNode {
	return &commandNode{children: map[string]*commandNode{}}
}

func (n *commandNode) add(path ...string) {
	for _, part := range path {
		child, ok := n.children[part]
		if !ok {
			child = newCommandNode()
			n.children[part] = child
		}
		n = child
	}
}

func (n *commandNode) lookup(tokens []string) (*commandNode, int) {
	cur := n
	for i, tok := range tokens {
		next, ok := cur.children[tok]
		if !ok {
			return cur, i
		}
		cur = next
	}
	return cur, len(tokens)
}

func liveCommandTree() *commandNode {
	root := newCommandNode()
	var walk func(n *commandNode, c *cli.Command)
	walk = func(n *commandNode, c *cli.Command) {
		for _, sub := range c.Commands {
			if sub.Hidden && sub.Name == "patch-filter" {
				n.add("patch-filter")
				continue
			}
			if sub.Hidden {
				continue
			}
			child := newCommandNode()
			for _, name := range sub.Names() {
				n.children[name] = child
			}
			walk(child, sub)
		}
	}
	walk(root, New())
	root.add("completion")
	return root
}

var (
	hintRe    = regexp.MustCompile(`treeman ([a-z][a-z0-9-]*)`)
	wordRe    = regexp.MustCompile(`^[a-z][a-z0-9-]*`)
	flagOrArg = regexp.MustCompile(`^(-|<)`)
)

func commandTokens(s string) []string {
	var tokens []string
	rest := s
	for {
		m := wordRe.FindString(rest)
		if m == "" {
			return tokens
		}
		tokens = append(tokens, m)
		rest = rest[len(m):]
		if !strings.HasPrefix(rest, " ") {
			return tokens
		}
		rest = strings.TrimLeft(rest, " ")
	}
}

func removalsByFirstToken() map[string]string {
	out := map[string]string{}
	for old := range removedCommands {
		first, _, _ := strings.Cut(old, " ")
		out[first] = old
	}
	return out
}

func TestRemovedCommandsAreGoneAndReplacementsExist(t *testing.T) {
	root := liveCommandTree()
	for old, replacement := range removedCommands {
		if _, used := root.lookup(strings.Fields(old)); used == len(strings.Fields(old)) {
			t.Errorf("removed command %q still resolves in the tree", old)
		}
		fields := strings.Fields(replacement)
		node, used := root.lookup(fields)
		if used == 0 {
			t.Errorf("replacement %q for %q names no command", replacement, old)
			continue
		}
		if used < len(fields) && !flagOrArg.MatchString(fields[used]) && len(node.children) > 0 {
			t.Errorf("replacement %q for %q names no command after %q", replacement, old, fields[:used])
		}
	}
}

func TestEveryHintNamesALiveCommand(t *testing.T) {
	root := liveCommandTree()
	removed := removalsByFirstToken()
	for _, dir := range []string{"../../cmd", "../../internal", "../../pkg"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				checkHintLiterals(t, path, value, root, removed)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
}

func checkHintLiterals(t *testing.T, path, value string, root *commandNode, removed map[string]string) {
	t.Helper()
	for _, m := range hintRe.FindAllStringSubmatchIndex(value, -1) {
		first := value[m[2]:m[3]]
		if _, ok := root.children[first]; !ok {
			if old, wasRemoved := removed[first]; wasRemoved {
				t.Errorf("%s: hint mentions removed command %q (now %q): %q", path, old, removedCommands[old], value)
			}
			continue
		}
		tokens := commandTokens(value[m[0]+len("treeman "):])
		node := root
		walked := ""
		for i, tok := range tokens {
			if walked == "" {
				walked = tok
				node = node.children[tok]
			} else {
				candidate := walked + " " + tok
				if replacement, wasRemoved := removedCommands[candidate]; wasRemoved {
					t.Errorf("%s: hint mentions removed command %q (now %q): %q", path, candidate, replacement, value)
					break
				}
				if len(node.children) == 0 {
					break
				}
				next, ok := node.children[tok]
				if !ok {
					if _, top := root.children[tok]; top && i > 0 {
						t.Errorf("%s: hint mentions %q, which is not under %q: %q", path, candidate, walked, value)
					}
					break
				}
				node = next
				walked = candidate
			}
		}
	}
}
