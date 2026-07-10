package jsluice

import "testing"

func findURL(urls []*URL, wantType, wantURL string) *URL {
	for _, match := range urls {
		if match.Type == wantType && match.URL == wantURL {
			return match
		}
	}

	return nil
}

func assertHasURL(t *testing.T, urls []*URL, wantType, wantURL string) {
	t.Helper()

	if findURL(urls, wantType, wantURL) != nil {
		return
	}

	t.Fatalf("expected URL type=%q url=%q in %#v", wantType, wantURL, urls)
}

func assertMissingURL(t *testing.T, urls []*URL, wantType, wantURL string) {
	t.Helper()

	if findURL(urls, wantType, wantURL) != nil {
		t.Fatalf("did not expect URL type=%q url=%q in %#v", wantType, wantURL, urls)
	}
}

func assertHasFields(t *testing.T, actual []string, want ...string) {
	t.Helper()

	seen := make(map[string]struct{}, len(actual))
	for _, item := range actual {
		seen[item] = struct{}{}
	}

	for _, item := range want {
		if _, exists := seen[item]; !exists {
			t.Fatalf("expected %q in %#v", item, actual)
		}
	}
}

func TestAnalyzerBasicURLs(t *testing.T) {
	a := NewAnalyzer([]byte(`
		function foo(){
			document.location = "/logout"
		}
	`))

	urls := a.GetURLs()

	if len(urls) < 1 {
		t.Errorf("Expected at least 1 URL; got %d", len(urls))
	}

	if urls[0].URL != "/logout" {
		t.Errorf("Expected first URL to be '/logout'; got %s", urls[0].URL)
	}
}

func TestAnalyzerBasicSecrets(t *testing.T) {
	a := NewAnalyzer([]byte(`
		function foo(){
			return {
				awsKey: "AKIAIOSFODNN7EXAMPLE",
				secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
			}
		}
	`))

	secrets := a.GetSecrets()

	if len(secrets) != 1 {
		t.Errorf("Expected exactly 1 secret; got %d", len(secrets))
	}

	if secrets[0].Kind != "AWSAccessKey" {
		t.Errorf("Expected first secret kind to be AWSAccessKey; got %s", secrets[0].Kind)
	}
}

func TestIsProbablyHTML(t *testing.T) {
	cases := []struct {
		in       []byte
		expected bool
	}{
		{[]byte("var foo = bar"), false},
		{[]byte(" \t\nvar foo = bar"), false},
		{[]byte("lol this isn't even JavaScript"), false},
		{[]byte("<!doctype html><html>"), true},
		{[]byte(" \t\n<div><p>"), true},
	}

	for _, c := range cases {
		actual := isProbablyHTML(c.in)

		if actual != c.expected {
			t.Errorf("want %t for isProbablyHTML(%q); have %t", c.expected, c.in, actual)
		}
	}
}

func TestAnalyzerResolvesModernURLExpressions(t *testing.T) {
	a := NewAnalyzer([]byte(
		"const base = \"/api\";\n" +
			"const downloadURL = \"/downloads\";\n" +
			"const root = \"/root\";\n" +
			"const locationTarget = `${root}/v1`;\n" +
			"const endpointVar = \"/xhr/\" + tenantId;\n" +
			"const apiRoot = \"/service\";\n" +
			"fetch(base + \"/users\");\n" +
			"fetch(downloadURL);\n" +
			"location.href = locationTarget;\n" +
			"xhr.open(\"GET\", endpointVar);\n" +
			"$.ajax({ url: apiRoot + \"/v2\" });\n",
	))

	urls := a.GetURLs()

	assertHasURL(t, urls, "fetch", "/api/users")
	assertHasURL(t, urls, "fetch", "/downloads")
	assertHasURL(t, urls, "locationAssignment", "EXPR/v1")
	assertHasURL(t, urls, "XMLHttpRequest.open", "/xhr/EXPR")
	assertHasURL(t, urls, "$.ajax", "/service/v2")
	assertMissingURL(t, urls, "stringLiteral", "/api")
	assertMissingURL(t, urls, "stringLiteral", "/root")
}

func TestAnalyzerHandlesModernRequestBuilders(t *testing.T) {
	a := NewAnalyzer([]byte(
		"const apiRoot = \"https://example.com\";\n" +
			"const requestURL = new URL(\"/api/users\", apiRoot);\n" +
			"const params = new URLSearchParams({ page: \"1\", q: term });\n" +
			"fetch(requestURL, { method: \"POST\", body: params });\n" +
			"fetch(\"/search?\" + new URLSearchParams({ page: \"1\", q: term }));\n" +
			"window.open(new URL(\"/docs\", apiRoot));\n",
	))

	urls := a.GetURLs()

	assertHasURL(t, urls, "new URL", "https://example.com/api/users")
	assertHasURL(t, urls, "window.open", "https://example.com/docs")
	assertMissingURL(t, urls, "stringLiteral", "https://example.com")
	assertMissingURL(t, urls, "stringLiteral", "/search?")

	fetchRequest := findURL(urls, "fetch", "/api/users")
	if fetchRequest == nil {
		t.Fatalf("expected fetch match for requestURL in %#v", urls)
	}
	assertHasFields(t, fetchRequest.BodyParams, "page", "q")
	if fetchRequest.ContentType != "application/x-www-form-urlencoded; charset=UTF-8" {
		t.Fatalf("expected URLSearchParams fetch content-type, have %q", fetchRequest.ContentType)
	}

	fetchSearch := findURL(urls, "fetch", "/search?page=1&q=EXPR")
	if fetchSearch == nil {
		t.Fatalf("expected fetch match for URLSearchParams query string in %#v", urls)
	}
	assertHasFields(t, fetchSearch.QueryParams, "page", "q")
}

func TestAnalyzerBuildsConfiguredRequestURLs(t *testing.T) {
	a := NewAnalyzer([]byte(
		"this.secureGet([N.widgetApiDomain], \"/stk-url\", {\n" +
			"  query: { cate_id: e, sticker_id: t },\n" +
			"  headers: { Authorization: sign(\"/stk-url\", \"\") }\n" +
			"});\n",
	))

	urls := a.GetURLs()

	assertHasURL(t, urls, "this.secureGet", "/stk-url?cate_id=EXPR&sticker_id=EXPR")
	assertMissingURL(t, urls, "stringLiteral", "/stk-url")
	assertMissingURL(t, urls, "Object(_e.d)", "/stk-url")
}

func TestAnalyzerHandlesWrapperURLVariablesAndEmptySettings(t *testing.T) {
	a := NewAnalyzer([]byte(
		"this.getZUserInfo = async () => this.get([N.widgetApiDomain], \"/zuser\", {});\n" +
			"this.followOA = async e => {\n" +
			"  const path = \"/oa/follow\";\n" +
			"  const params = { oaid: e };\n" +
			"  return this.get([N.widgetApiDomain], path, {\n" +
			"    query: params,\n" +
			"    headers: { Authorization: sign(path, JSON.stringify(params)) }\n" +
			"  });\n" +
			"};\n",
	))

	urls := a.GetURLs()

	assertHasURL(t, urls, "this.get", "/zuser")
	assertHasURL(t, urls, "this.get", "/oa/follow?oaid=EXPR")
	assertMissingURL(t, urls, "stringLiteral", "/zuser")
	assertMissingURL(t, urls, "stringLiteral", "/oa/follow")
}

func TestAnalyzerResolvesTernaryURLVariable(t *testing.T) {
	a := NewAnalyzer([]byte(
		"const s = condition ? \"/login\" : \"/login-as-guest\";\n" +
			"this.get([domain], s, {\n" +
			"  query: { oaId: a },\n" +
			"  headers: { Authorization: sign(s, \"\") }\n" +
			"});\n",
	))

	urls := a.GetURLs()

	assertHasURL(t, urls, "this.get", "/login?oaId=EXPR")
	assertMissingURL(t, urls, "stringLiteral", "/login")
	assertMissingURL(t, urls, "stringLiteral", "/login-as-guest")
}

func TestAnalyzerDetectsSpreadBodyParams(t *testing.T) {
	a := NewAnalyzer([]byte(
		"this.securePost2(e, \"/api/message/sms\", {\n" +
			"  query: { zpw_type: 30, zpw_ver: 74, nretry: 0 },\n" +
			"  body: { ...t, zwp: 0, type: 0, globalId: s },\n" +
			"  enk: a,\n" +
			"  headers: { Authorization: sign(\"/api/message/sms\", \"\") }\n" +
			"});\n",
	))

	urls := a.GetURLs()

	match := findURL(urls, "this.securePost2", "/api/message/sms?zpw_type=EXPR&zpw_ver=EXPR&nretry=EXPR")
	if match == nil {
		t.Fatalf("expected securePost2 match for /api/message/sms in %#v", urls)
	}
	assertHasFields(t, match.BodyParams, "zwp", "type", "globalId", "...")
	if match.Method != "POST" {
		t.Fatalf("expected method POST, got %q", match.Method)
	}
}

func TestAnalyzerInfersMethodFromSuffixedWrapper(t *testing.T) {
	a := NewAnalyzer([]byte(
		"this.securePostB(e, \"/upload/chunk\", {\n" +
			"  enk: n,\n" +
			"  query: { fileId: x },\n" +
			"  body: o\n" +
			"});\n",
	))

	urls := a.GetURLs()

	match := findURL(urls, "this.securePostB", "/upload/chunk?fileId=EXPR")
	if match == nil {
		t.Fatalf("expected securePostB match in %#v", urls)
	}
	if match.Method != "POST" {
		t.Fatalf("expected method POST, got %q", match.Method)
	}
}

func findPageParam(params []*PageParam, wantSource, wantParam string) *PageParam {
	for _, p := range params {
		if p.Source == wantSource && p.Param == wantParam {
			return p
		}
	}
	return nil
}

func TestAnalyzerExtractsPageParams(t *testing.T) {
	a := NewAnalyzer([]byte(`
		var redirect = new URLSearchParams(location.search).get("redirect");
		if (new URLSearchParams(location.search).has("debug")) {
			console.log("debug mode");
		}
		const pageURL = new URL(window.location.href);
		const allScopes = pageURL.searchParams.getAll("scope");
	`))

	params := a.GetPageParams()

	cases := []struct {
		source string
		param  string
	}{
		{"URLSearchParams.get", "redirect"},
		{"URLSearchParams.has", "debug"},
		{"URL.searchParams.getAll", "scope"},
	}

	for _, tc := range cases {
		if findPageParam(params, tc.source, tc.param) == nil {
			t.Errorf("expected param source=%q param=%q in %#v", tc.source, tc.param, params)
		}
	}
}

func TestAnalyzerExtractsAliasedPageParams(t *testing.T) {
	a := NewAnalyzer([]byte(`
		const key = "redirect3";
		const urlParams2 = new URLSearchParams(window.location.search);
		const redirect3 = urlParams2.get(key);

		const currentURL = new URL(window.location.href);
		const params = currentURL.searchParams;
		const view = params.get("view");

		this.params = new URLSearchParams(location.search);
		if (this.params.has("debug")) {
			console.log(redirect3, view);
		}
	`))

	params := a.GetPageParams()

	cases := []struct {
		source string
		param  string
	}{
		{"URLSearchParams.get", "redirect3"},
		{"URL.searchParams.get", "view"},
		{"URLSearchParams.has", "debug"},
	}

	for _, tc := range cases {
		if findPageParam(params, tc.source, tc.param) == nil {
			t.Errorf("expected param source=%q param=%q in %#v", tc.source, tc.param, params)
		}
	}
}

func TestAnalyzerPageParamsUseFirstArgumentOnly(t *testing.T) {
	a := NewAnalyzer([]byte(`
		const p = new URLSearchParams(location.search);
		const v = p.get("wanted", "ignored");
	`))

	params := a.GetPageParams()

	if findPageParam(params, "URLSearchParams.get", "wanted") == nil {
		t.Errorf("expected first argument 'wanted' to be reported in %#v", params)
	}
	if findPageParam(params, "URLSearchParams.get", "ignored") != nil {
		t.Errorf("second argument 'ignored' must not be reported as a param in %#v", params)
	}
}

func TestAnalyzerPageParamsAreDeduplicated(t *testing.T) {
	a := NewAnalyzer([]byte(`
		const p = new URLSearchParams(location.search);
		p.get("token");
		p.get("token");
		p.get("token");
	`))

	params := a.GetPageParams()

	count := 0
	for _, p := range params {
		if p.Source == "URLSearchParams.get" && p.Param == "token" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected 'token' exactly once after de-duplication, got %d in %#v", count, params)
	}
}

func TestAnalyzerExtractsHelperPageParams(t *testing.T) {
	a := NewAnalyzer([]byte(`
		var a = getParameterByName("redirect");
		var b = utils.getQueryParam("view");
		var c = getUrlParameter("id");
		var d = unrelatedFunction("notAParam");
	`))

	params := a.GetPageParams()

	cases := []struct {
		source string
		param  string
	}{
		{"getParameterByName", "redirect"},
		{"getQueryParam", "view"},
		{"getUrlParameter", "id"},
	}

	for _, tc := range cases {
		if findPageParam(params, tc.source, tc.param) == nil {
			t.Errorf("expected helper param source=%q param=%q in %#v", tc.source, tc.param, params)
		}
	}

	if findPageParam(params, "unrelatedFunction", "notAParam") != nil {
		t.Errorf("call to an unrecognized function must not be reported in %#v", params)
	}
}
