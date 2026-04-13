package jsluice

import (
	"strings"
)

func matchConfiguredRequests() URLMatcher {
	return URLMatcher{"call_expression", func(n *Node) *URL {
		match := configuredRequestCall(n)
		if match == nil {
			return nil
		}

		return match
	}}
}

func configuredRequestCall(n *Node) *URL {
	if !n.IsValid() || n.Type() != "call_expression" {
		return nil
	}

	callName := n.ChildByFieldName("function").Content()
	if excludesConfiguredRequestCall(callName) {
		return nil
	}

	arguments := n.ChildByFieldName("arguments")
	settingsNode := requestSettingsArgument(arguments)
	settings := requestSettingsObject(settingsNode)
	urlNode := configuredRequestURLNode(callName, arguments, settingsNode, settings)
	if !urlNode.IsValid() {
		return nil
	}

	if !settingsNode.IsValid() && !isHTTPMethodWrapperCall(callName) {
		return nil
	}

	urlValue := collapseConfiguredRequestURL(urlNode, settings)
	if !MaybeURL(urlValue) {
		return nil
	}

	headers := settings.GetObject("headers")
	method := configuredRequestMethod(callName, settings)
	bodyNode := requestBodyNode(settings)
	bodyParams := configuredRequestBodyParams(bodyNode)
	contentType := headers.GetStringI("content-type", "")
	if len(bodyParams) > 0 && contentType == "" {
		contentType = "application/x-www-form-urlencoded; charset=UTF-8"
	}

	return &URL{
		URL:         urlValue,
		Method:      method,
		BodyParams:  bodyParams,
		Headers:     headers.AsMap(),
		ContentType: contentType,
		Type:        callName,
		Source:      n.Content(),
	}
}

func requestSettingsObject(settingsNode *Node) Object {
	if settingsNode.IsValid() {
		return settingsNode.AsObject()
	}

	return Object{}
}

func configuredRequestURLNode(callName string, arguments, settingsNode *Node, settings Object) *Node {
	urlNode := resolveRequestValueNode(settings.GetNode("url"))
	if urlNode.IsStringy() && MaybeURL(urlNode.CollapsedString()) {
		return urlNode
	}

	if settingsNode.IsValid() || isHTTPMethodWrapperCall(callName) {
		return requestURLArgument(arguments, settingsNode)
	}

	return nil
}

func excludesConfiguredRequestCall(callName string) bool {
	if callName == "fetch" || callName == "window.open" || callName == "open" {
		return true
	}

	lower := strings.ToLower(callName)
	return strings.HasSuffix(lower, "$.get") ||
		strings.HasSuffix(lower, "$.post") ||
		strings.HasSuffix(lower, "$.ajax") ||
		strings.HasSuffix(lower, "jquery.get") ||
		strings.HasSuffix(lower, "jquery.post") ||
		strings.HasSuffix(lower, "jquery.ajax")
}

func requestSettingsArgument(arguments *Node) *Node {
	if !arguments.IsValid() {
		return nil
	}

	for _, arg := range arguments.NamedChildren() {
		if !arg.IsValid() || arg.Type() != "object" {
			continue
		}

		settings := arg.AsObject()
		if hasRequestSettings(settings) {
			return arg
		}
	}

	return nil
}

func hasRequestSettings(settings Object) bool {
	for _, key := range []string{"url", "baseURL", "query", "params", "body", "data", "method", "type", "headers", "enk"} {
		if settings.GetNode(key).IsValid() {
			return true
		}
	}

	return false
}

func requestURLArgument(arguments, settingsNode *Node) *Node {
	if !arguments.IsValid() {
		return nil
	}

	for _, arg := range arguments.NamedChildren() {
		if !arg.IsValid() || sameUnderlyingNode(arg, settingsNode) {
			continue
		}

		if !arg.IsStringy() {
			continue
		}

		if MaybeURL(arg.CollapsedString()) {
			return arg
		}
	}

	return nil
}

func requestQueryNode(settings Object) *Node {
	queryNode := settings.GetNode("query")
	if queryNode.IsValid() {
		return resolveRequestValueNode(queryNode)
	}

	paramsNode := settings.GetNode("params")
	if paramsNode.IsValid() {
		return resolveRequestValueNode(paramsNode)
	}

	return nil
}

func requestBodyNode(settings Object) *Node {
	bodyNode := settings.GetNode("body")
	if bodyNode.IsValid() {
		return resolveRequestValueNode(bodyNode)
	}

	dataNode := settings.GetNode("data")
	if dataNode.IsValid() {
		return resolveRequestValueNode(dataNode)
	}

	return nil
}

func resolveRequestValueNode(n *Node) *Node {
	if !n.IsValid() {
		return nil
	}

	if n.Type() == "identifier" {
		if resolved := n.resolveLocalIdentifier(); resolved.IsValid() {
			return resolved
		}
	}

	return n
}

func collapseConfiguredRequestURL(urlNode *Node, settings Object) string {
	urlValue := urlNode.CollapsedString()
	baseNode := resolveRequestValueNode(settings.GetNode("baseURL"))
	if baseNode.IsStringy() {
		urlValue = combineConstructedURL(baseNode.CollapsedString(), urlValue)
	}

	queryNode := requestQueryNode(settings)
	return appendQueryNode(urlValue, queryNode)
}

func appendQueryNode(urlValue string, queryNode *Node) string {
	if !queryNode.IsValid() {
		return urlValue
	}

	queryValue := collapseRequestQuery(queryNode)
	if queryValue == "" {
		return urlValue
	}

	separator := "?"
	if strings.Contains(urlValue, "?") {
		separator = "&"
		if strings.HasSuffix(urlValue, "?") || strings.HasSuffix(urlValue, "&") {
			separator = ""
		}
	}

	return urlValue + separator + strings.TrimPrefix(queryValue, "?")
}

func collapseRequestQuery(queryNode *Node) string {
	if !queryNode.IsValid() {
		return ""
	}

	if queryNode.Type() == "object" {
		parts := make([]string, 0, queryNode.NamedChildCount())
		for _, pair := range queryNode.NamedChildren() {
			if pair.Type() != "pair" {
				continue
			}

			key := DecodeString(pair.ChildByFieldName("key").RawString())
			value := pair.ChildByFieldName("value").CollapsedString()
			if value == "" {
				value = ExpressionPlaceholder
			}
			parts = append(parts, key+"="+value)
		}

		return strings.Join(parts, "&")
	}

	if queryNode.IsStringy() {
		return strings.TrimPrefix(queryNode.CollapsedString(), "?")
	}

	return ""
}

func configuredRequestMethod(callName string, settings Object) string {
	method := settings.GetString("method", settings.GetString("type", ""))
	if method != "" {
		return strings.ToUpper(method)
	}

	if inferred := requestMethodFromCallName(callName); inferred != "" {
		return inferred
	}

	return ""
}

func isHTTPMethodWrapperCall(callName string) bool {
	return requestMethodFromCallName(callName) != ""
}

func requestMethodFromCallName(callName string) string {
	segment := callName
	if index := strings.LastIndex(segment, "."); index >= 0 {
		segment = segment[index+1:]
	}

	lower := strings.ToLower(segment)
	for _, method := range []struct {
		suffix string
		result string
	}{
		{"secureget", "GET"},
		{"securepost", "POST"},
		{"secureput", "PUT"},
		{"securepatch", "PATCH"},
		{"securedelete", "DELETE"},
		{"securehead", "HEAD"},
		{"secureoptions", "OPTIONS"},
		{"get", "GET"},
		{"post", "POST"},
		{"put", "PUT"},
		{"patch", "PATCH"},
		{"delete", "DELETE"},
		{"head", "HEAD"},
		{"options", "OPTIONS"},
	} {
		if lower == method.suffix || strings.HasPrefix(lower, method.suffix) {
			return method.result
		}
	}

	return ""
}

func configuredRequestBodyParams(bodyNode *Node) []string {
	if !bodyNode.IsValid() {
		return nil
	}

	if bodyNode.Type() == "object" {
		keys := bodyNode.AsObject().GetKeys()
		if objectHasSpreadElement(bodyNode) {
			keys = append(keys, "...")
		}
		return unique(keys)
	}

	return urlSearchParamsKeys(bodyNode)
}

func objectHasSpreadElement(n *Node) bool {
	if !n.IsValid() {
		return false
	}
	for i := 0; i < n.NamedChildCount(); i++ {
		if n.NamedChild(i).Type() == "spread_element" {
			return true
		}
	}
	return false
}

func isConfiguredRequestURLArgument(n *Node) bool {
	arguments := n.Parent()
	if !arguments.IsValid() || arguments.Type() != "arguments" {
		return false
	}

	call := arguments.Parent()
	match := configuredRequestCall(call)
	if match == nil {
		return false
	}

	settingsNode := requestSettingsArgument(arguments)
	settings := requestSettingsObject(settingsNode)
	callName := call.ChildByFieldName("function").Content()

	return sameUnderlyingNode(configuredRequestURLNode(callName, arguments, settingsNode, settings), n)
}

func isNestedConfiguredRequestHelperCall(n *Node) bool {
	for current := n.Parent(); current.IsValid(); current = current.Parent() {
		if current.Type() == "call_expression" && !sameUnderlyingNode(current, n) && configuredRequestCall(current) != nil {
			return true
		}

		switch current.Type() {
		case "program", "statement_block":
			return false
		}
	}

	return false
}

func isInsideNestedConfiguredRequestHelperCall(n *Node) bool {
	for current := n.Parent(); current.IsValid(); current = current.Parent() {
		if current.Type() == "call_expression" {
			return isNestedConfiguredRequestHelperCall(current)
		}

		switch current.Type() {
		case "program", "statement_block":
			return false
		}
	}

	return false
}
