package jsluice

import (
	"net/url"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

func constructorMatches(name, target string) bool {
	return name == target || strings.HasSuffix(name, "."+target)
}

func isURLConstructor(n *Node) bool {
	return n.IsValid() &&
		n.Type() == "new_expression" &&
		constructorMatches(n.ChildByFieldName("constructor").Content(), "URL")
}

func isURLSearchParamsConstructor(n *Node) bool {
	return n.IsValid() &&
		n.Type() == "new_expression" &&
		constructorMatches(n.ChildByFieldName("constructor").Content(), "URLSearchParams")
}

func (n *Node) collapsedNewExpression(identifierHops int, seen map[*sitter.Node]bool) collapsedStringResult {
	switch {
	case isURLConstructor(n):
		return n.collapsedConstructedURL(identifierHops, seen)
	case isURLSearchParamsConstructor(n):
		return n.collapsedURLSearchParams(identifierHops, seen)
	default:
		return collapsedStringResult{value: ExpressionPlaceholder}
	}
}

func (n *Node) collapsedConstructedURL(identifierHops int, seen map[*sitter.Node]bool) collapsedStringResult {
	args := n.ChildByFieldName("arguments")
	referenceNode := args.NamedChild(0)
	if !referenceNode.IsValid() {
		return collapsedStringResult{value: ExpressionPlaceholder}
	}

	reference := referenceNode.collapsedString(identifierHops, seen)
	if !reference.stringy {
		return collapsedStringResult{value: ExpressionPlaceholder}
	}

	baseNode := args.NamedChild(1)
	if !baseNode.IsValid() {
		return reference
	}

	base := baseNode.collapsedString(identifierHops, seen)

	return collapsedStringResult{
		value:   combineConstructedURL(base.value, reference.value),
		stringy: true,
	}
}

func (n *Node) collapsedURLSearchParams(identifierHops int, seen map[*sitter.Node]bool) collapsedStringResult {
	args := n.ChildByFieldName("arguments")
	firstArg := args.NamedChild(0)
	if !firstArg.IsValid() {
		return collapsedStringResult{value: "", stringy: true}
	}

	if firstArg.Type() == "object" {
		return collapsedStringResult{
			value:   collapseURLSearchParamsObject(firstArg, identifierHops, seen),
			stringy: true,
		}
	}

	collapsed := firstArg.collapsedString(identifierHops, seen)
	if collapsed.stringy {
		return collapsed
	}

	return collapsedStringResult{value: ExpressionPlaceholder, stringy: true}
}

func collapseURLSearchParamsObject(n *Node, identifierHops int, seen map[*sitter.Node]bool) string {
	parts := make([]string, 0, n.NamedChildCount())

	for _, pair := range n.NamedChildren() {
		if pair.Type() != "pair" {
			continue
		}

		key := DecodeString(pair.ChildByFieldName("key").RawString())
		value := pair.ChildByFieldName("value").collapsedString(identifierHops, seen)
		if value.value == "" {
			value.value = ExpressionPlaceholder
		}

		parts = append(parts, key+"="+value.value)
	}

	return strings.Join(parts, "&")
}

func combineConstructedURL(base, reference string) string {
	if reference == "" {
		return ""
	}

	lowerReference := strings.ToLower(reference)
	if strings.HasPrefix(lowerReference, "http://") ||
		strings.HasPrefix(lowerReference, "https://") ||
		strings.HasPrefix(reference, "//") {
		return reference
	}

	baseURL, baseErr := url.Parse(base)
	referenceURL, referenceErr := url.Parse(reference)
	if baseErr == nil && referenceErr == nil {
		joined := baseURL.ResolveReference(referenceURL).String()
		if joined != "" && joined != "." {
			return joined
		}
	}

	if strings.HasPrefix(reference, "/") || strings.HasPrefix(reference, "./") || strings.HasPrefix(reference, "../") {
		return reference
	}

	if base == "" || base == ExpressionPlaceholder {
		return reference
	}

	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(reference, "/")
}

func matchModernURLBuilders() URLMatcher {
	return URLMatcher{"new_expression", func(n *Node) *URL {
		if !isURLConstructor(n) {
			return nil
		}

		collapsed := n.CollapsedString()
		if !MaybeURL(collapsed) {
			return nil
		}

		return &URL{
			URL:    collapsed,
			Type:   "new URL",
			Source: n.Content(),
		}
	}}
}

func urlSearchParamsKeys(n *Node) []string {
	if !n.IsValid() {
		return nil
	}

	target := n
	if target.Type() == "identifier" {
		if resolved := target.resolveLocalIdentifier(); resolved.IsValid() {
			target = resolved
		}
	}

	if !isURLSearchParamsConstructor(target) {
		return nil
	}

	args := target.ChildByFieldName("arguments")
	firstArg := args.NamedChild(0)
	if !firstArg.IsValid() {
		return []string{}
	}

	if firstArg.Type() == "object" {
		return unique(firstArg.AsObject().GetKeys())
	}

	if firstArg.IsStringy() {
		return parseQueryParamKeys(firstArg.CollapsedString())
	}

	return nil
}

func parseQueryParamKeys(query string) []string {
	values, err := url.ParseQuery(strings.TrimPrefix(query, "?"))
	if err != nil {
		return nil
	}

	keys := make([]string, 0, len(values))
	for key := range values {
		if key == "" || key == ExpressionPlaceholder {
			continue
		}
		keys = append(keys, key)
	}

	return unique(keys)
}

func isDirectArgumentToNewURL(n *Node) bool {
	parent := n.Parent()
	if !parent.IsValid() || parent.Type() != "arguments" {
		return false
	}

	return isURLConstructor(parent.Parent())
}
