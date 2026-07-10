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
//
// Each distinct (source, param) pair is returned only once, even if the
// same parameter is read in many places, so that output isn't flooded
// with duplicates from large files.
func (a *Analyzer) GetPageParams() []*PageParam {
	out := make([]*PageParam, 0)
	seen := make(map[[2]string]struct{})

	matchers := AllPageParamMatchers()

	if a.userPageParamMatchers != nil {
		matchers = append(matchers, a.userPageParamMatchers...)
	}

	// Group matchers by query so each distinct query is executed only
	// once, and stream results through the matchers rather than holding
	// every match in memory (queries such as the helper-call one match a
	// large fraction of a file's call expressions).
	order := make([]string, 0, len(matchers))
	byQuery := make(map[string][]PageParamMatcher)
	for _, m := range matchers {
		if _, exists := byQuery[m.Query]; !exists {
			order = append(order, m.Query)
		}
		byQuery[m.Query] = append(byQuery[m.Query], m)
	}

	for _, query := range order {
		grouped := byQuery[query]
		a.QueryMulti(query, func(qr QueryResult) {
			for _, m := range grouped {
				match := m.Fn(qr)
				if match == nil {
					continue
				}

				key := [2]string{match.Source, match.Param}
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, match)
			}
		})
	}
	return out
}

// AllPageParamMatchers returns the default list of PageParamMatchers
func AllPageParamMatchers() []PageParamMatcher {
	return []PageParamMatcher{
		matchURLSearchParamReads(),
		matchQueryParamHelperReads(),
	}
}

// matchURLSearchParamReads matches reads such as:
//
//	new URLSearchParams(window.location.search).get("param")
//	params.get("param")
//	this.params.has("param")
//	pageUrl.searchParams.getAll("param")
func matchURLSearchParamReads() PageParamMatcher {
	// The whole arguments node is captured rather than each argument so
	// that only the first argument is treated as the parameter name.
	// get/getAll take a single argument, and has(name, value) uses only
	// the first as the name, so later arguments are never param names.
	query := `
(call_expression
  function: (member_expression
    object: (_) @object
    property: (property_identifier) @method)
  arguments: (arguments) @args) @call
`
	return PageParamMatcher{
		Query: query,
		Fn: func(qr QueryResult) *PageParam {
			receiver := qr.Get("object")
			method := qr.Get("method")
			args := qr.Get("args")

			if receiver == nil || method == nil || args == nil {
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

			name := stringParamName(args.NamedChild(0))
			if name == "" {
				return nil
			}

			return &PageParam{
				Param:  name,
				Source: source + "." + readMethod,
			}
		},
	}
}

// matchQueryParamHelperReads matches calls to well-known URL query
// parameter helper functions, where the first string argument is the
// name of the parameter being read. It handles both bare and method
// call forms, e.g:
//
//	getParameterByName("redirect")
//	utils.getQueryParam("view")
func matchQueryParamHelperReads() PageParamMatcher {
	query := `
(call_expression
  function: [
    (identifier) @fn
    (member_expression property: (property_identifier) @fn)
  ]
  arguments: (arguments) @args) @call
`
	return PageParamMatcher{
		Query: query,
		Fn: func(qr QueryResult) *PageParam {
			fn := qr.Get("fn")
			args := qr.Get("args")

			if fn == nil || args == nil {
				return nil
			}

			helper := queryParamHelper(fn.Content())
			if helper == "" {
				return nil
			}

			name := stringParamName(args.NamedChild(0))
			if name == "" {
				return nil
			}

			return &PageParam{
				Param:  name,
				Source: helper,
			}
		},
	}
}

// stringParamName returns the decoded string value of a parameter-name
// argument, or "" if the node isn't a usable string literal (e.g. it is
// missing, non-stringy, or collapses to only an expression placeholder).
func stringParamName(param *Node) string {
	if !param.IsValid() || !param.IsStringy() {
		return ""
	}

	name := DecodeString(param.CollapsedString())
	if name == "" || name == ExpressionPlaceholder {
		return ""
	}

	return name
}

func pageParamReadMethod(method string) string {
	switch method {
	case "get", "getAll", "has":
		return method
	default:
		return ""
	}
}

// queryParamHelper returns the canonical name of a well-known URL query
// parameter helper function, or "" if the name isn't a recognized
// helper. Only names that are specific to URL parameter extraction are
// included, to keep false positives low.
func queryParamHelper(name string) string {
	switch name {
	case "getParameterByName",
		"getQueryParam", "getQueryParameter",
		"getUrlParam", "getUrlParameter",
		"getURLParam", "getURLParameter":
		return name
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
