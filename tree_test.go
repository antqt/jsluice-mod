package jsluice

import (
	"strconv"
	"testing"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/javascript"
)

func TestCollapsedString(t *testing.T) {
	cases := []struct {
		JS       []byte
		Expected string
	}{
		{[]byte(`"./login.php?redirect="+url`), "./login.php?redirect=EXPR"},
		{[]byte(`'/path/'+['one', 'two', 'three'].join('/')`), "/path/EXPR"},
		{[]byte(`someVar`), "EXPR"},
	}

	parser := sitter.NewParser()
	parser.SetLanguage(javascript.GetLanguage())

	for i, c := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			tree := parser.Parse(nil, c.JS)
			root := NewNode(tree.RootNode(), c.JS)

			// Example tree:
			//   program
			//     expression_statement
			//       binary_expression
			//         left: string ("./login.php?redirect=")
			//         right: identifier (url)
			//
			// We want the binary_expression to pass to CollapsedString, which is
			// the first Named Child of the first Named Child of the root node.
			actual := root.NamedChild(0).NamedChild(0).CollapsedString()

			if actual != c.Expected {
				t.Errorf("want %s for CollapsedString(%s), have: %s", c.Expected, c.JS, actual)
			}
		})
	}
}

func captureNode(t *testing.T, js []byte, query, capture string) *Node {
	t.Helper()

	parser := sitter.NewParser()
	parser.SetLanguage(javascript.GetLanguage())

	tree := parser.Parse(nil, js)
	root := NewNode(tree.RootNode(), js)

	var match *Node
	root.QueryMulti(query, func(qr QueryResult) {
		if match != nil {
			return
		}
		match = qr.Get(capture)
	})

	if !match.IsValid() {
		t.Fatalf("expected capture %q for query %q in %q", capture, query, js)
	}

	return match
}

func TestCollapsedStringModernNodes(t *testing.T) {
	cases := []struct {
		name      string
		js        []byte
		query     string
		capture   string
		expected  string
		isStringy bool
	}{
		{
			name:      "template string",
			js:        []byte("const url = `/api/${id}`"),
			query:     "(template_string) @match",
			capture:   "match",
			expected:  "/api/EXPR",
			isStringy: true,
		},
		{
			name:      "parenthesized expression",
			js:        []byte("const url = (\"/x/\" + value)"),
			query:     "(parenthesized_expression) @match",
			capture:   "match",
			expected:  "/x/EXPR",
			isStringy: true,
		},
		{
			name:      "single hop identifier in concatenation",
			js:        []byte("const base = \"/api\"; fetch(base + \"/users\")"),
			query:     "(binary_expression) @match",
			capture:   "match",
			expected:  "/api/users",
			isStringy: true,
		},
		{
			name:      "identifier to template string",
			js:        []byte("const root = \"/api\"; const url = `${root}/v1`; location.href = url"),
			query:     "(assignment_expression right: (identifier) @match)",
			capture:   "match",
			expected:  "EXPR/v1",
			isStringy: true,
		},
		{
			name:      "new URL constructor",
			js:        []byte("const root = \"https://example.com\"; const url = new URL(\"/api\", root)"),
			query:     "(new_expression) @match",
			capture:   "match",
			expected:  "https://example.com/api",
			isStringy: true,
		},
		{
			name:      "URLSearchParams concatenation",
			js:        []byte("fetch(\"/search?\" + new URLSearchParams({ page: \"1\", q: term }))"),
			query:     "(binary_expression) @match",
			capture:   "match",
			expected:  "/search?page=1&q=EXPR",
			isStringy: true,
		},
		{
			name:      "ternary expression picks first string branch",
			js:        []byte("const s = cond ? \"/login\" : \"/other\""),
			query:     "(ternary_expression) @match",
			capture:   "match",
			expected:  "/login",
			isStringy: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := captureNode(t, tc.js, tc.query, tc.capture)

			if got := n.CollapsedString(); got != tc.expected {
				t.Fatalf("want %s for CollapsedString(%s), have %s", tc.expected, tc.js, got)
			}

			if got := n.IsStringy(); got != tc.isStringy {
				t.Fatalf("want %t for IsStringy(%s), have %t", tc.isStringy, tc.js, got)
			}
		})
	}
}
