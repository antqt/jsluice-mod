package jsluice

func shouldSkipStringLiteralMatch(n *Node) bool {
	if !n.IsValid() {
		return true
	}

	return isDirectArgumentToNewURL(n) ||
		isConfiguredRequestURLArgument(n) ||
		isInsideNestedConfiguredRequestHelperCall(n) ||
		isConfiguredRequestSourceLiteral(n) ||
		isEmbeddedStringBuilderFragment(n) ||
		isStringBuilderSourceLiteral(n)
}

func isConfiguredRequestSourceLiteral(n *Node) bool {
	parent := n.Parent()
	if !parent.IsValid() {
		return false
	}

	// String inside a ternary: const s = cond ? "/login" : "/other"
	if parent.Type() == "ternary_expression" {
		return isConfiguredRequestSourceLiteral(parent)
	}

	scope := parent.enclosingScope()
	if !scope.IsValid() {
		return false
	}

	switch parent.Type() {
	case "variable_declarator":
		if !sameUnderlyingNode(parent.ChildByFieldName("value"), n) {
			return false
		}

		name := parent.ChildByFieldName("name")
		if !name.IsValid() || name.Type() != "identifier" {
			return false
		}

		return hasLaterConfiguredRequestURLUsage(scope, name.Content(), parent.EndByte())
	case "assignment_expression":
		if !sameUnderlyingNode(parent.ChildByFieldName("right"), n) {
			return false
		}

		name := parent.ChildByFieldName("left")
		if !name.IsValid() || name.Type() != "identifier" {
			return false
		}

		return hasLaterConfiguredRequestURLUsage(scope, name.Content(), parent.EndByte())
	default:
		return false
	}
}

func hasLaterConfiguredRequestURLUsage(scope *Node, name string, afterByte uint32) bool {
	found := false
	scope.Query("(identifier) @id", func(candidate *Node) {
		if found || !candidate.IsValid() {
			return
		}

		if candidate.Content() != name || candidate.StartByte() <= afterByte {
			return
		}

		if candidate.enclosingScope().node != scope.node || isBindingIdentifier(candidate) {
			return
		}

		if isConfiguredRequestURLUse(candidate) {
			found = true
		}
	})

	return found
}

func isConfiguredRequestURLUse(n *Node) bool {
	arguments := n.Parent()
	if !arguments.IsValid() || arguments.Type() != "arguments" {
		return false
	}

	call := arguments.Parent()
	if configuredRequestCall(call) == nil {
		return false
	}

	settingsNode := requestSettingsArgument(arguments)
	settings := requestSettingsObject(settingsNode)
	callName := call.ChildByFieldName("function").Content()

	return sameUnderlyingNode(configuredRequestURLNode(callName, arguments, settingsNode, settings), n)
}

func isEmbeddedStringBuilderFragment(n *Node) bool {
	literal := n.CollapsedString()

	for current := n.Parent(); current.IsValid(); current = current.Parent() {
		switch current.Type() {
		case "binary_expression", "template_string", "new_expression":
			if isStringBuilderExpression(current) && current.CollapsedString() != literal {
				return true
			}
		case "program", "statement_block":
			return false
		}
	}

	return false
}

func isStringBuilderSourceLiteral(n *Node) bool {
	parent := n.Parent()
	if !parent.IsValid() {
		return false
	}

	scope := parent.enclosingScope()
	if !scope.IsValid() {
		return false
	}

	switch parent.Type() {
	case "variable_declarator":
		if !sameUnderlyingNode(parent.ChildByFieldName("value"), n) {
			return false
		}

		name := parent.ChildByFieldName("name")
		if !name.IsValid() || name.Type() != "identifier" {
			return false
		}

		return hasLaterStringBuilderUsage(scope, name.Content(), parent.EndByte())
	case "assignment_expression":
		if !sameUnderlyingNode(parent.ChildByFieldName("right"), n) {
			return false
		}

		name := parent.ChildByFieldName("left")
		if !name.IsValid() || name.Type() != "identifier" {
			return false
		}

		return hasLaterStringBuilderUsage(scope, name.Content(), parent.EndByte())
	default:
		return false
	}
}

func hasLaterStringBuilderUsage(scope *Node, name string, afterByte uint32) bool {
	found := false
	scope.Query("(identifier) @id", func(candidate *Node) {
		if found || !candidate.IsValid() {
			return
		}

		if candidate.Content() != name || candidate.StartByte() <= afterByte {
			return
		}

		if candidate.enclosingScope().node != scope.node || isBindingIdentifier(candidate) {
			return
		}

		if isStringBuilderUsage(candidate) {
			found = true
		}
	})

	return found
}

func isBindingIdentifier(n *Node) bool {
	parent := n.Parent()
	if !parent.IsValid() {
		return false
	}

	switch parent.Type() {
	case "variable_declarator":
		return sameUnderlyingNode(parent.ChildByFieldName("name"), n)
	case "assignment_expression":
		return sameUnderlyingNode(parent.ChildByFieldName("left"), n)
	default:
		return false
	}
}

func isStringBuilderUsage(n *Node) bool {
	for current := n; current.IsValid(); current = current.Parent() {
		switch current.Type() {
		case "binary_expression", "template_string", "new_expression":
			if isStringBuilderExpression(current) {
				return true
			}
		case "program", "statement_block":
			return false
		}
	}

	return false
}

func isStringBuilderExpression(n *Node) bool {
	if !n.IsValid() {
		return false
	}

	switch n.Type() {
	case "binary_expression":
		return n.ChildCount() >= 3 && n.Child(1).Content() == "+"
	case "template_string":
		return true
	case "new_expression":
		return isURLConstructor(n) || isURLSearchParamsConstructor(n)
	default:
		return false
	}
}

func sameUnderlyingNode(a, b *Node) bool {
	return a.IsValid() && b.IsValid() && a.node == b.node
}
