package jsluice

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ditashi/jsbeautifier-go/jsbeautifier"
	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/javascript"
)

// compiledQueryCache memoizes compiled tree-sitter queries by their
// source string. Compiling a query with sitter.NewQuery is expensive
// (it crosses into cgo and parses the query DSL), and jsluice runs the
// same handful of query strings over and over — once per QueryMulti
// call, which includes recursive identifier resolution. A *sitter.Query
// is immutable once compiled and can be shared across many QueryCursors
// (and goroutines), so caching it removes the dominant cost when
// analyzing large files. Cached queries live for the process lifetime
// and are intentionally never Close()d.
var (
	compiledQueryCache   = make(map[string]*sitter.Query)
	compiledQueryCacheMu sync.RWMutex
)

// compileQuery returns a compiled tree-sitter query for the given query
// string, reusing a previously compiled query when possible.
func compileQuery(query string) (*sitter.Query, error) {
	compiledQueryCacheMu.RLock()
	q, ok := compiledQueryCache[query]
	compiledQueryCacheMu.RUnlock()
	if ok {
		return q, nil
	}

	compiledQueryCacheMu.Lock()
	defer compiledQueryCacheMu.Unlock()

	// Another goroutine may have compiled it while we waited for the lock.
	if q, ok := compiledQueryCache[query]; ok {
		return q, nil
	}

	q, err := sitter.NewQuery([]byte(query), javascript.GetLanguage())
	if err != nil {
		return nil, err
	}
	compiledQueryCache[query] = q
	return q, nil
}

// ExpressionPlaceholder is the string used to replace any
// expressions when string concatenations are collapsed. E.g:
//
//	"prefix" + someVar + "suffix"
//
// Would become:
//
//	prefixEXPRsuffix
var ExpressionPlaceholder = "EXPR"

type collapsedStringResult struct {
	value   string
	stringy bool
}

// Node is a wrapper around a tree-sitter node. It serves as
// an attachment point for convenience methods, and also to
// store the raw JavaScript source that is a required argument
// for many tree-sitter functions.
type Node struct {
	node        *sitter.Node
	source      []byte
	captureName string

	// cache holds per-tree memoized data (currently the scope
	// binding index used by local identifier resolution). It is
	// shared by every Node derived from the same parse tree via
	// child(). It may be nil for Nodes created directly with
	// NewNode, in which case resolution falls back to re-scanning.
	cache *resolveCache
}

// NewNode creates a new Node for the provided tree-sitter
// node and a byte-slice containing the JavaScript source.
// The source provided should be the complete source code
// and not just the source for the node in question.
func NewNode(n *sitter.Node, source []byte) *Node {
	return &Node{
		node:   n,
		source: source,
		cache:  newResolveCache(),
	}
}

// child creates a Node for a tree-sitter node that is derived from
// the receiver (a child, sibling, parent, or query capture). It
// propagates the source and the shared per-tree cache so that
// memoization works across the whole traversal.
func (n *Node) child(sn *sitter.Node) *Node {
	return &Node{
		node:   sn,
		source: n.source,
		cache:  n.cache,
	}
}

// AsObject returns a Node as jsluice's internal object type,
// to allow the fetching of keys etc
func (n *Node) AsObject() Object {
	return NewObject(n, n.source)
}

// Content returns the source code for a particular node.
func (n *Node) Content() string {
	if n.node == nil {
		return ""
	}
	return n.node.Content(n.source)
}

// Type returns the tree-sitter type string for a Node.
// E.g. string, object, call_expression. If the node is
// nil then an empty string is returned.
func (n *Node) Type() string {
	if n.node == nil {
		return ""
	}
	return n.node.Type()
}

// Fetches a child Node from a named field. For example,
// the 'pair' node has two fields: key, and value.
func (n *Node) ChildByFieldName(name string) *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.ChildByFieldName(name))
}

// Child returns the child Node at the provided index
func (n *Node) Child(index int) *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.Child(index))
}

// NamedChild returns the 'named' child Node at the provided
// index. Tree-sitter considers a child to be named if it has
// a name in the syntax tree. Things like brackets are not named,
// but things like variables and function calls are named.
// See https://tree-sitter.github.io/tree-sitter/using-parsers#named-vs-anonymous-nodes
// for more details.
func (n *Node) NamedChild(index int) *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.NamedChild(index))
}

// ChildCount returns the number of children a node has
func (n *Node) ChildCount() int {
	if !n.IsValid() {
		return 0
	}
	return int(n.node.ChildCount())
}

// NamedChildCount returns the number of named children a Node has.
func (n *Node) NamedChildCount() int {
	if !n.IsValid() {
		return 0
	}
	return int(n.node.NamedChildCount())
}

// Childten returns a slide of *Node containing all children for a node
func (n *Node) Children() []*Node {
	count := n.ChildCount()
	out := make([]*Node, 0, count)

	for i := 0; i < count; i++ {
		out = append(out, n.Child(i))
	}

	return out
}

// NamedChildren returns a slice of *Node containg all
// named children for a node.
func (n *Node) NamedChildren() []*Node {
	count := n.NamedChildCount()
	out := make([]*Node, 0, count)

	for i := 0; i < count; i++ {
		out = append(out, n.NamedChild(i))
	}

	return out
}

// NextSibling returns the next sibling in the tree
func (n *Node) NextSibling() *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.NextSibling())
}

// NextNamedSibling returns the next named sibling in the tree
func (n *Node) NextNamedSibling() *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.NextNamedSibling())
}

// PrevSibling returns the previous sibling in the tree
func (n *Node) PrevSibling() *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.PrevSibling())
}

// PrevNamedSibling returns the previous named sibling in the tree
func (n *Node) PrevNamedSibling() *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.PrevNamedSibling())
}

// CollapsedString takes a node representing a URL and attempts to make it
// at least somewhat easily parseable. It's common to build URLs out
// of variables and function calls so we want to turn something like:
//
//	'./upload.php?profile='+res.id+'&show='+$('.participate_modal_container').attr('data-val')
//
// Into something more like:
//
//	./upload.php?profile=EXPR&show=EXPR
//
// The value of ExpressionPlaceholder is used as a placeholder, defaulting to 'EXPR'
func (n *Node) CollapsedString() string {
	return n.collapse().value
}

// collapse computes the collapsed-string result once, returning both the
// collapsed value and whether the node is "stringy". Callers that need
// both should use this instead of calling CollapsedString and IsStringy
// separately, which would compute (and resolve identifiers) twice.
func (n *Node) collapse() collapsedStringResult {
	return n.collapsedString(1, make(map[*sitter.Node]bool))
}

// IsValid returns true if the *Node and the underlying
// tree-sitter node are both not nil.
func (n *Node) IsValid() bool {
	return n != nil && n.node != nil
}

// RawString returns the raw JavaScript representation
// of a string (i.e. escape sequences are left undecoded)
// but with the surrounding quotes removed.
func (n *Node) RawString() string {
	return dequote(n.Content())
}

// DecodedString returns a fully decoded version of a
// JavaScript string. It is just a convenience wrapper
// around the DecodeString function.
func (n *Node) DecodedString() string {
	return DecodeString(n.Content())
}

// AsGoType returns a representation of a Node as a native
// Go type, defaulting to a string containing the JavaScript
// source for the Node. Return types are:
//
//	string => string
//	number => int, float64
//	object => map[string]any
//	array  => []any
//	false  => false
//	true   => true
//	null   => nil
//	other  => string
func (n *Node) AsGoType() any {
	if n == nil {
		return nil
	}

	switch n.Type() {
	case "string":
		return n.DecodedString()
	case "number":
		return n.AsNumber()
	case "object":
		return n.AsMap()
	case "array":
		return n.AsArray()
	case "false":
		return false
	case "true":
		return true
	case "null":
		return nil
	default:
		return n.Content()
	}
}

// AsMap returns a representation of the Node as a map[string]any
func (n *Node) AsMap() map[string]any {
	if n.Type() != "object" {
		return map[string]any{}
	}

	pairs := n.NamedChildren()

	out := make(map[string]any, len(pairs))

	for _, pair := range pairs {
		if pair.Type() != "pair" {
			continue
		}

		key := DecodeString(pair.ChildByFieldName("key").RawString())
		value := pair.ChildByFieldName("value").AsGoType()

		out[key] = value
	}
	return out
}

// AsArray returns a representation of the Node as a []any
func (n *Node) AsArray() []any {
	if n.Type() != "array" {
		return []any{}
	}

	values := n.NamedChildren()

	out := make([]any, 0, len(values))

	for _, v := range values {
		out = append(out, v.AsGoType())
	}

	return out
}

// AsNumber returns a representation of the Node as an int or float64.
//
// Note: hex, octal etc number formats are currently unsupported
func (n *Node) AsNumber() any {
	if n.Type() != "number" {
		return 0
	}

	// TODO: handle hex, octal etc

	content := n.Content()
	if strings.Contains(content, ".") {
		// float
		f, err := strconv.ParseFloat(content, 64)
		if err != nil {
			return 0
		}
		return f
	}

	// int
	i, err := strconv.ParseInt(content, 10, 64)
	if err != nil {
		return 0
	}
	return i
}

// Parent returns the Parent Node for a Node
func (n *Node) Parent() *Node {
	if !n.IsValid() {
		return nil
	}
	return n.child(n.node.Parent())
}

// StartByte returns the byte offset at which the node starts.
func (n *Node) StartByte() uint32 {
	if !n.IsValid() {
		return 0
	}
	return n.node.StartByte()
}

// EndByte returns the byte offset immediately after the node ends.
func (n *Node) EndByte() uint32 {
	if !n.IsValid() {
		return 0
	}
	return n.node.EndByte()
}

// IsNamed returns true if the underlying node is named
func (n *Node) IsNamed() bool {
	if !n.IsValid() {
		return false
	}
	return n.node.IsNamed()
}

// ForEachChild iterates over a node's children in a depth-first
// manner, calling the supplied function for each node
func (n *Node) ForEachChild(fn func(*Node)) {
	it := sitter.NewIterator(n.node, sitter.DFSMode)

	it.ForEach(func(sn *sitter.Node) error {
		fn(n.child(sn))
		return nil
	})
}

// ForEachNamedChild iterates over a node's named children in a
// depth-first manner, calling the supplied function for each node
func (n *Node) ForEachNamedChild(fn func(*Node)) {
	it := sitter.NewNamedIterator(n.node, sitter.DFSMode)

	it.ForEach(func(sn *sitter.Node) error {
		fn(n.child(sn))
		return nil
	})
}

// Format outputs a nicely formatted version of the source code for the
// Node. Formatting is done by https://github.com/ditashi/jsbeautifier-go/
func (n *Node) Format() (string, error) {
	source := n.Content()
	return jsbeautifier.Beautify(&source, jsbeautifier.DefaultOptions())
}

// Query executes a tree-sitter query on a specific Node.
// Nodes captured by the query are passed one at a time to the
// provided callback function.
//
// See https://tree-sitter.github.io/tree-sitter/using-parsers#pattern-matching-with-queries
// for query syntax documentation.
func (n *Node) Query(query string, fn func(*Node)) {
	n.QueryMulti(query, func(qr QueryResult) {
		for _, n := range qr {
			fn(n)
		}
	})
}

// QueryResult is a map of capture names to the corresponding nodes that they matched
type QueryResult map[string]*Node

// NewQueryResult returns a QueryResult containing the provided *Nodes
func NewQueryResult(nodes ...*Node) QueryResult {
	out := make(QueryResult)

	for _, n := range nodes {
		out.Add(n)
	}

	return out
}

// Add accepts a *Node and adds it to the QueryResult,
// provided it has a valid CaptureName
func (qr QueryResult) Add(n *Node) {
	key := n.CaptureName()
	if key == "" {
		return
	}
	qr[key] = n
}

// Has returns true if the QueryResult contains a *Node
// for the provided capture name
func (qr QueryResult) Has(captureName string) bool {
	_, exists := qr[captureName]
	return exists
}

// Get returns the corresponding *Node for the provided
// capture name, or nil if no such *Node exists
func (qr QueryResult) Get(captureName string) *Node {
	if !qr.Has(captureName) {
		return nil
	}
	return qr[captureName]
}

// QueryMulti executes a tree-sitter query on a specific Node.
// Nodes captured by the query are grouped into a QueryResult
// and passed to the provided callback function.
//
// See https://tree-sitter.github.io/tree-sitter/using-parsers#pattern-matching-with-queries
// for query syntax documentation.
func (n *Node) QueryMulti(query string, fn func(QueryResult)) {
	if !n.IsValid() {
		return
	}
	q, err := compileQuery(query)
	if err != nil {
		return
	}

	qc := sitter.NewQueryCursor()
	defer qc.Close()

	qc.Exec(q, n.node)

	for {
		match, exists := qc.NextMatch()
		if !exists || match == nil {
			break
		}

		match = qc.FilterPredicates(match, n.source)

		qr := NewQueryResult()

		for _, capture := range match.Captures {
			node := n.child(capture.Node)
			node.captureName = q.CaptureNameForId(capture.Index)
			qr.Add(node)
		}
		if len(qr) == 0 {
			continue
		}
		fn(qr)
	}
}

// IsStringy returns true if a Node is a string
// or can be collapsed into a partially-known string.
func (n *Node) IsStringy() bool {
	return n.collapse().stringy
}

func (n *Node) collapsedString(identifierHops int, seen map[*sitter.Node]bool) collapsedStringResult {
	if !n.IsValid() {
		return collapsedStringResult{}
	}

	if seen[n.node] {
		return collapsedStringResult{value: ExpressionPlaceholder}
	}

	seen[n.node] = true
	defer delete(seen, n.node)

	switch n.Type() {
	case "string":
		return collapsedStringResult{value: n.RawString(), stringy: true}
	case "template_string":
		return collapsedStringResult{value: n.collapsedTemplateString(), stringy: true}
	case "template_substitution":
		return collapsedStringResult{value: ExpressionPlaceholder, stringy: true}
	case "string_fragment":
		return collapsedStringResult{value: n.Content(), stringy: true}
	case "parenthesized_expression":
		return n.NamedChild(0).collapsedString(identifierHops, seen)
	case "binary_expression":
		if n.ChildCount() < 3 || n.Child(1).Content() != "+" {
			return collapsedStringResult{value: ExpressionPlaceholder}
		}

		left := n.ChildByFieldName("left").collapsedString(identifierHops, seen)
		right := n.ChildByFieldName("right").collapsedString(identifierHops, seen)

		return collapsedStringResult{
			value:   fmt.Sprintf("%s%s", left.value, right.value),
			stringy: left.stringy || right.stringy,
		}
	case "new_expression":
		return n.collapsedNewExpression(identifierHops, seen)
	case "ternary_expression":
		consequence := n.ChildByFieldName("consequence").collapsedString(identifierHops, seen)
		if consequence.stringy {
			return consequence
		}
		alternative := n.ChildByFieldName("alternative").collapsedString(identifierHops, seen)
		if alternative.stringy {
			return alternative
		}
		return collapsedStringResult{value: ExpressionPlaceholder}
	case "identifier":
		if identifierHops <= 0 {
			return collapsedStringResult{value: ExpressionPlaceholder}
		}

		resolved := n.resolveLocalIdentifier()
		if !resolved.IsValid() {
			return collapsedStringResult{value: ExpressionPlaceholder}
		}

		return resolved.collapsedString(identifierHops-1, seen)
	default:
		return collapsedStringResult{value: ExpressionPlaceholder}
	}
}

func (n *Node) collapsedTemplateString() string {
	if !n.IsValid() || n.Type() != "template_string" {
		return ""
	}

	out := &strings.Builder{}
	last := int(n.StartByte()) + 1
	end := int(n.EndByte()) - 1

	for i := 0; i < n.ChildCount(); i++ {
		child := n.Child(i)
		if !child.IsValid() {
			continue
		}

		start := int(child.StartByte())
		if start > last {
			out.Write(n.source[last:start])
		}

		switch child.Type() {
		case "template_substitution":
			out.WriteString(ExpressionPlaceholder)
		case "string_fragment":
			out.WriteString(child.Content())
		}

		last = int(child.EndByte())
	}

	if last < end {
		out.Write(n.source[last:end])
	}

	return out.String()
}

func (n *Node) resolveLocalIdentifier() *Node {
	if !n.IsValid() || n.Type() != "identifier" {
		return nil
	}

	return n.resolveLocalReference()
}

func (n *Node) resolveLocalReference() *Node {
	if !n.IsValid() {
		return nil
	}

	switch n.Type() {
	case "identifier", "member_expression":
	default:
		return nil
	}

	scope := n.enclosingScope()
	if !scope.IsValid() {
		return nil
	}

	// Fast path: use the per-tree scope binding index. This avoids
	// re-scanning the whole scope (potentially the entire file in a
	// minified bundle) for every identifier reference, which was the
	// dominant cost when analyzing large files. The index resolves to
	// the same binding the scan below would: the most recent binding
	// of the name, declared directly in the scope, that ends at or
	// before this reference.
	if n.cache != nil {
		bindings := n.cache.bindingsForScope(scope)[n.Content()]

		before := n.StartByte()
		var best *sitter.Node
		for _, b := range bindings {
			if b.endByte > before {
				// bindings are sorted by endByte ascending, so
				// everything from here on is after the reference.
				break
			}
			best = b.value
		}

		if best == nil {
			return nil
		}
		return n.child(best)
	}

	// Fallback for Nodes created without a cache (e.g. via NewNode
	// directly): re-scan the scope. Behaviourally identical to the
	// fast path above, just slower.
	container := n.directChildWithin(scope)
	if !container.IsValid() {
		return nil
	}

	name := n.Content()
	if value := scope.resolveReferenceInNode(container, name, n.StartByte()); value != nil {
		return value
	}

	for sibling := container.PrevNamedSibling(); sibling.IsValid(); sibling = sibling.PrevNamedSibling() {
		if value := scope.resolveReferenceInNode(sibling, name, ^uint32(0)); value != nil {
			return value
		}
	}

	return nil
}

// bindingQuery matches the local bindings (variable declarations and
// plain assignments) considered by local identifier resolution.
const bindingQuery = `
	[
		(variable_declarator
			name: (_) @name
			value: (_) @value
		) @binding

		(assignment_expression
			left: (_) @name
			right: (_) @value
		) @binding
	]
`

// scopeBinding records a single binding of a name declared directly
// within a scope: the byte offset at which the binding ends and the
// tree-sitter node holding its assigned value.
type scopeBinding struct {
	endByte uint32
	value   *sitter.Node
}

// resolveCache memoizes, per parse tree, the bindings declared directly
// within each scope so that identifier resolution does not have to
// re-scan the scope for every reference. It is shared by every Node
// derived from the same tree via child().
type resolveCache struct {
	mu     sync.Mutex
	scopes map[*sitter.Node]map[string][]scopeBinding
}

func newResolveCache() *resolveCache {
	return &resolveCache{
		scopes: make(map[*sitter.Node]map[string][]scopeBinding),
	}
}

// bindingsForScope returns the binding index for a scope keyed by name,
// building and caching it on first use. Each name's bindings are sorted
// by ending byte offset ascending. The returned map must not be mutated.
func (c *resolveCache) bindingsForScope(scope *Node) map[string][]scopeBinding {
	c.mu.Lock()
	defer c.mu.Unlock()

	if idx, ok := c.scopes[scope.node]; ok {
		return idx
	}

	idx := make(map[string][]scopeBinding)
	scope.QueryMulti(bindingQuery, func(qr QueryResult) {
		binding := qr.Get("binding")
		nameNode := qr.Get("name")
		valueNode := qr.Get("value")

		if !binding.IsValid() || !nameNode.IsValid() || !valueNode.IsValid() {
			return
		}

		if binding.Type() == "assignment_expression" && binding.Child(1).Content() != "=" {
			return
		}

		// Only bindings declared directly within this scope count;
		// bindings inside nested scopes resolve within their own scope.
		if s := binding.enclosingScope(); !s.IsValid() || s.node != scope.node {
			return
		}

		name := nameNode.Content()
		idx[name] = append(idx[name], scopeBinding{
			endByte: binding.EndByte(),
			value:   valueNode.node,
		})
	})

	for name := range idx {
		bindings := idx[name]
		sort.Slice(bindings, func(i, j int) bool {
			return bindings[i].endByte < bindings[j].endByte
		})
	}

	c.scopes[scope.node] = idx
	return idx
}

func (n *Node) enclosingScope() *Node {
	for current := n; current.IsValid(); current = current.Parent() {
		switch current.Type() {
		case "program", "statement_block":
			return current
		}
	}

	return nil
}

func (n *Node) directChildWithin(ancestor *Node) *Node {
	if !n.IsValid() || !ancestor.IsValid() {
		return nil
	}

	for current := n; current.IsValid(); current = current.Parent() {
		parent := current.Parent()
		if !parent.IsValid() {
			return nil
		}

		if parent.node == ancestor.node {
			return current
		}
	}

	return nil
}

func (n *Node) resolveBindingInNode(container *Node, name string, beforeByte uint32) *Node {
	return n.resolveReferenceInNode(container, name, beforeByte)
}

func (n *Node) resolveReferenceInNode(container *Node, name string, beforeByte uint32) *Node {
	if !n.IsValid() || !container.IsValid() {
		return nil
	}

	const query = `
		[
			(variable_declarator
				name: (_) @name
				value: (_) @value
			) @binding

			(assignment_expression
				left: (_) @name
				right: (_) @value
			) @binding
		]
	`

	var best *Node
	var bestEnd uint32

	container.QueryMulti(query, func(qr QueryResult) {
		binding := qr.Get("binding")
		nameNode := qr.Get("name")
		valueNode := qr.Get("value")

		if !binding.IsValid() || !nameNode.IsValid() || !valueNode.IsValid() {
			return
		}

		if nameNode.Content() != name {
			return
		}

		if binding.Type() == "assignment_expression" && binding.Child(1).Content() != "=" {
			return
		}

		if binding.EndByte() > beforeByte {
			return
		}

		scope := binding.enclosingScope()
		if !scope.IsValid() || scope.node != n.node {
			return
		}

		if best == nil || binding.EndByte() > bestEnd {
			best = valueNode
			bestEnd = binding.EndByte()
		}
	})

	return best
}

// CaptureName returns the name given to a node in a
// query if one exists, and an empty string otherwise
func (n *Node) CaptureName() string {
	return n.captureName
}

// dequote removes surround quotes from the provided string
func dequote(in string) string {
	return strings.Trim(in, "'\"`")
}

// content returns the source for the provided tree-sitter
// node, checking if the node is nil first.
func content(n *sitter.Node, source []byte) string {
	if n == nil {
		return ""
	}
	return n.Content(source)
}

// PrintTree returns a string representation of the syntax tree
// for the provided JavaScript source
func PrintTree(source []byte) string {
	parser := sitter.NewParser()
	parser.SetLanguage(javascript.GetLanguage())

	tree := parser.Parse(nil, source)
	root := tree.RootNode()

	return getTree(root, source)
}

// getTree does the actual heavy lifting and recursion for PrintTree
// TODO: provide a way to print the tree as a JSON object?
func getTree(n *sitter.Node, source []byte) string {

	out := &strings.Builder{}

	c := sitter.NewTreeCursor(n)
	defer c.Close()

	// walkies
	depth := 0
	recurse := true
	for {
		if recurse && c.CurrentNode().IsNamed() {
			fieldName := c.CurrentFieldName()
			if fieldName != "" {
				fieldName += ": "
			}

			contentStr := ""
			if c.CurrentNode().ChildCount() == 0 || c.CurrentNode().Type() == "string" {
				contentStr = fmt.Sprintf(" (%s)", content(c.CurrentNode(), source))
			}
			fmt.Fprintf(out, "%s%s%s%s\n", strings.Repeat("  ", depth), fieldName, c.CurrentNode().Type(), contentStr)
		}

		// descend into the tree
		if recurse && c.GoToFirstChild() {
			recurse = true
			depth++
			continue
		}

		// move sideways
		if c.GoToNextSibling() {
			recurse = true
			continue
		}

		// climb back up the tree, but make sure we don't descend right back to where we were
		if c.GoToParent() {
			depth--
			recurse = false
			continue
		}
		break
	}

	return strings.TrimSpace(out.String())
}
