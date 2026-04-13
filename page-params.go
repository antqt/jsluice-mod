package jsluice

// A PageParam represents a parameter read from the page URL,
// for example via new URLSearchParams(window.location.search).get("token").
type PageParam struct {
	// The name of the parameter, e.g. "token"
	Param string `json:"param"`

	// A description of where the param value came from, e.g. "URLSearchParams.get"
	Source string `json:"source"`

	// The filename in which the match was found
	Filename string `json:"filename,omitempty"`
}

// A PageParamMatcher is a tree-sitter query to find relevant nodes
// in the parse tree, and a function to inspect those nodes,
// returning any PageParam that is found.
type PageParamMatcher struct {
	Query string
	Fn    func(QueryResult) *PageParam
}

// AddPageParamMatcher allows custom PageParamMatchers to be added to the Analyzer
func (a *Analyzer) AddPageParamMatcher(m PageParamMatcher) {
	if a.userPageParamMatchers == nil {
		a.userPageParamMatchers = make([]PageParamMatcher, 0)
	}
	a.userPageParamMatchers = append(a.userPageParamMatchers, m)
}

// AddPageParamMatchers allows multiple custom PageParamMatchers to be added to the Analyzer
func (a *Analyzer) AddPageParamMatchers(ms []PageParamMatcher) {
	if a.userPageParamMatchers == nil {
		a.userPageParamMatchers = make([]PageParamMatcher, 0)
	}
	a.userPageParamMatchers = append(a.userPageParamMatchers, ms...)
}

// GetPageParams searches the JavaScript source code for page input
// parameters (e.g. URL query parameters read via URLSearchParams)
// and returns a slice of results.
func (a *Analyzer) GetPageParams() []*PageParam {
	out := make([]*PageParam, 0)

	nodeCache := make(map[string][]QueryResult)

	matchers := AllPageParamMatchers()

	if a.userPageParamMatchers != nil {
		matchers = append(matchers, a.userPageParamMatchers...)
	}

	for _, m := range matchers {
		if _, exists := nodeCache[m.Query]; !exists {
			results := make([]QueryResult, 0)
			a.QueryMulti(m.Query, func(qr QueryResult) {
				results = append(results, qr)
			})
			nodeCache[m.Query] = results
		}

		for _, qr := range nodeCache[m.Query] {
			match := m.Fn(qr)
			if match == nil {
				continue
			}
			out = append(out, match)
		}
	}
	return out
}

// AllPageParamMatchers returns the default list of PageParamMatchers
func AllPageParamMatchers() []PageParamMatcher {
	return []PageParamMatcher{
		matchURLSearchParamReads(),
	}
}

// matchURLSearchParamReads matches reads such as:
//
//	new URLSearchParams(window.location.search).get("param")
//	params.get("param")
//	this.params.has("param")
//	pageUrl.searchParams.getAll("param")
func matchURLSearchParamReads() PageParamMatcher {
	query := `
(call_expression
  function: (member_expression
	object: (_) @object
    property: (property_identifier) @method)
	arguments: (arguments (_) @param)) @call
`
	return PageParamMatcher{
		Query: query,
		Fn: func(qr QueryResult) *PageParam {
			receiver := qr.Get("object")
			method := qr.Get("method")
			param := qr.Get("param")

			if receiver == nil || method == nil || param == nil {
				return nil
			}

			readMethod := pageParamReadMethod(method.Content())
			if readMethod == "" {
				return nil
			}

			source := classifyPageParamReceiver(receiver, 4)
			if source == "" {
				return nil
			}

			if !param.IsStringy() {
				return nil
			}

			name := DecodeString(param.CollapsedString())
			if name == "" || name == ExpressionPlaceholder {
				return nil
			}

			return &PageParam{
				Param:  name,
				Source: source + "." + readMethod,
			}
		},
	}
}

func pageParamReadMethod(method string) string {
	switch method {
	case "get", "getAll", "has":
		return method
	default:
		return ""
	}
}

func classifyPageParamReceiver(n *Node, hops int) string {
	if !n.IsValid() || hops < 0 {
		return ""
	}

	switch n.Type() {
	case "parenthesized_expression":
		return classifyPageParamReceiver(n.NamedChild(0), hops)
	case "new_expression":
		if isURLSearchParamsConstructor(n) {
			return "URLSearchParams"
		}
		return ""
	case "identifier", "member_expression":
		if n.Type() == "member_expression" && n.ChildByFieldName("property").Content() == "searchParams" {
			if resolvesToURLObject(n.ChildByFieldName("object"), hops-1) {
				return "URL.searchParams"
			}
		}

		if hops == 0 {
			return ""
		}

		if resolved := n.resolveLocalReference(); resolved.IsValid() {
			return classifyPageParamReceiver(resolved, hops-1)
		}
	}

	return ""
}

func resolvesToURLObject(n *Node, hops int) bool {
	if !n.IsValid() || hops < 0 {
		return false
	}

	switch n.Type() {
	case "parenthesized_expression":
		return resolvesToURLObject(n.NamedChild(0), hops)
	case "new_expression":
		return isURLConstructor(n)
	case "identifier", "member_expression":
		if hops == 0 {
			return false
		}

		if resolved := n.resolveLocalReference(); resolved.IsValid() {
			return resolvesToURLObject(resolved, hops-1)
		}
	}

	return false
}
