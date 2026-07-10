package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	flag "github.com/spf13/pflag"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestExtractEndpointsFiltersHardAndSoftNotFoundResponses(t *testing.T) {
	notFoundPage := func(message string) string {
		return `<html><body><main class="not-found"><h1>` + message + `</h1></main></body></html>`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "endpoints" || r.Header.Get("Cookie") != "session=test" {
			http.Error(w, "missing request options", http.StatusBadRequest)
			return
		}

		switch r.URL.Path {
		case "/index.php":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
		case "/api/v1/users":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"id":1}]`)
		case "/api/v1/soft":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, notFoundPage("a different missing path"))
		case "/api/v1/private":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, notFoundPage("forbidden"))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, notFoundPage(r.URL.Path))
		}
	}))
	defer server.Close()

	opts := options{
		hostURL: server.URL,
		cookie:  "session=test",
		headers: []string{"X-Test: endpoints"},
	}
	probe, err := newEndpointProbe(opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.endpointProbe = probe

	source := []byte(fmt.Sprintf(`
		const base = %q;
		const direct = %q;
		fetch("/users");
		fetch("/soft");
		fetch("/gone");
		fetch("/private");
	`, server.URL+"/api/v1", server.URL+"/index.php"))

	output := make(chan string, 20)
	errs := make(chan error, 20)
	extractEndpoints(opts, "app.js", source, output, errs)
	close(output)
	close(errs)

	for err := range errs {
		t.Errorf("unexpected endpoint error: %v", err)
	}

	got := make(map[string]int)
	for line := range output {
		var result struct {
			URL         string `json:"url"`
			OriginalURL string `json:"originalUrl"`
			StatusCode  int    `json:"statusCode"`
			Filename    string `json:"filename"`
		}
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatalf("invalid JSON output %q: %v", line, err)
		}
		if result.OriginalURL == "" || result.Filename != "app.js" {
			t.Errorf("missing source metadata in %#v", result)
		}
		got[result.URL] = result.StatusCode
	}

	want := map[string]int{
		server.URL + "/index.php":    http.StatusOK,
		server.URL + "/api/v1/users": http.StatusOK,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("endpoints mismatch\n got: %v\nwant: %v", got, want)
	}
}

func TestEndpointProbeTreatsNotFoundRedirectAsSignature(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/not-exist-path", "/soft.php":
			http.Redirect(w, r, "/missing?from="+url.QueryEscape(r.URL.Path), http.StatusFound)
		case "/real.php":
			http.Redirect(w, r, "/welcome", http.StatusFound)
		case "/missing":
			if r.URL.Query().Get("from") == "/not-exist-path" {
				fmt.Fprint(w, `<main class="baseline-missing">baseline</main>`)
				return
			}
			// Deliberately use a different body structure. The matching redirect,
			// rather than the body fingerprint, must reject this candidate.
			fmt.Fprint(w, `<section class="different-missing"><p>candidate</p></section>`)
		case "/welcome":
			fmt.Fprint(w, `<article class="welcome">real endpoint</article>`)
		}
	}))
	defer server.Close()

	opts := options{hostURL: server.URL}
	probe, err := newEndpointProbe(opts)
	if err != nil {
		t.Fatal(err)
	}
	notFoundURL := server.URL + "/not-exist-path"
	signature, err := probe.prepareNotFoundFingerprint(notFoundURL)
	if err != nil {
		t.Fatal(err)
	}
	if signature.redirects == "" {
		t.Fatal("404 baseline did not record its redirect signature")
	}
	if want := "302:/missing?from={PATH}\n"; signature.redirects != want {
		t.Fatalf("redirect signature = %q, want %q", signature.redirects, want)
	}

	if _, endpoint, err := probe.check(server.URL+"/soft.php", []string{notFoundURL}); err != nil {
		t.Fatal(err)
	} else if endpoint {
		t.Fatal("candidate matching the 404 redirect signature was retained")
	}
	if _, endpoint, err := probe.check(server.URL+"/real.php", []string{notFoundURL}); err != nil {
		t.Fatal(err)
	} else if !endpoint {
		t.Fatal("candidate with a different redirect signature was discarded")
	}
}

func TestBuildEndpointCandidatesUsesHostURLFallback(t *testing.T) {
	fallback, err := url.Parse("https://example.com")
	if err != nil {
		t.Fatal(err)
	}

	candidates := buildEndpointCandidates(options{}, "app.js", []byte(`fetch("/users?id=1")`), fallback)
	if len(candidates) != 1 || candidates[0].url != "https://example.com/users?id=1" {
		t.Fatalf("unexpected fallback candidates: %#v", candidates)
	}
	if !reflect.DeepEqual(candidates[0].notFoundURLs, []string{"https://example.com/not-exist-path"}) {
		t.Fatalf("unexpected fallback 404 baseline: %#v", candidates[0].notFoundURLs)
	}
}

func TestExtractEndpointsUsesSeparateNotFoundSignatureForEveryCandidateBase(t *testing.T) {
	requestsA := make(map[string]int)
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsA[r.URL.Path]++
		switch r.URL.Path {
		case "/api/not-exist-path", "/api/users":
			fmt.Fprint(w, `<main class="host-a-missing"><h1>missing</h1></main>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer serverA.Close()

	requestsB := make(map[string]int)
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsB[r.URL.Path]++
		switch r.URL.Path {
		case "/api/not-exist-path":
			fmt.Fprint(w, `<section class="host-b-missing"><p>missing</p></section>`)
		case "/api/users":
			// This deliberately matches host A's missing structure. A global host A
			// signature would incorrectly discard this valid host B endpoint.
			fmt.Fprint(w, `<main class="host-a-missing"><h1>users</h1></main>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer serverB.Close()

	source := []byte(fmt.Sprintf(`
		const firstBase = %q;
		const secondBase = %q;
		fetch("/users");
	`, serverA.URL+"/api", serverB.URL+"/api"))
	probe, err := newEndpointProbe(options{})
	if err != nil {
		t.Fatal(err)
	}
	output := make(chan string, 10)
	errs := make(chan error, 10)
	extractEndpoints(options{endpointProbe: probe}, "app.js", source, output, errs)

	if len(errs) != 0 {
		t.Fatalf("unexpected endpoint error: %v", <-errs)
	}
	if len(output) != 1 {
		t.Fatalf("got %d endpoints, want one host-specific match", len(output))
	}
	var result struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(<-output), &result); err != nil {
		t.Fatal(err)
	}
	if want := serverB.URL + "/api/users"; result.URL != want {
		t.Fatalf("endpoint = %q, want %q", result.URL, want)
	}
	if requestsA["/api/not-exist-path"] != 1 || requestsB["/api/not-exist-path"] != 1 {
		t.Fatalf("each candidate base was not fingerprinted once: A=%v B=%v", requestsA, requestsB)
	}
}

func TestEndpointInvocationAllowsHostURLAfterFilename(t *testing.T) {
	flags := flag.NewFlagSet("jsluice", flag.ContinueOnError)
	var hostURL string
	flags.StringVar(&hostURL, "host-url", "", "")

	if err := flags.Parse([]string{"endpoints", "main.js", "--host-url", "https://example.com"}); err != nil {
		t.Fatal(err)
	}
	if hostURL != "https://example.com" {
		t.Fatalf("unexpected --host-url: %q", hostURL)
	}
	wantArgs := []string{"endpoints", "main.js"}
	if !reflect.DeepEqual(flags.Args(), wantArgs) {
		t.Fatalf("unexpected positional arguments: %v", flags.Args())
	}
}

func TestBuildEndpointCandidatesUsesHostedURLsAndProtocolScheme(t *testing.T) {
	fallback, err := url.Parse("http://fallback.example")
	if err != nil {
		t.Fatal(err)
	}

	source := []byte(`
		const page = "//www.example.com/view.jsp";
		const api = "https://api.example.com/v2";
		fetch("/users");
	`)
	candidates := buildEndpointCandidates(options{}, "app.js", source, fallback)
	got := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		got = append(got, candidate.url)
	}
	sort.Strings(got)

	want := []string{
		"http://www.example.com/users",
		"http://www.example.com/view.jsp",
		"https://api.example.com/v2/users",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("candidates mismatch\n got: %v\nwant: %v", got, want)
	}
}

func TestBuildEndpointCandidatesRemovesUnresolvableValues(t *testing.T) {
	fallback, err := url.Parse("https://fallback.example")
	if err != nil {
		t.Fatal(err)
	}

	source := []byte(`
		const dynamicHost = "https://{tenant}.example/api";
		const dynamicBase = "https://api.example/EXPR/v2";
		fetch("/users/{id}");
		fetch("/search?q=EXPR");
		fetch("/health");
	`)
	candidates := buildEndpointCandidates(options{}, "app.js", source, fallback)
	if len(candidates) != 1 || candidates[0].url != "https://fallback.example/health" {
		t.Fatalf("unexpected candidates containing unresolved values: %#v", candidates)
	}
}

func TestFilterResolvableCandidatesUsesDNSAndCachesResults(t *testing.T) {
	lookups := make(map[string]int)
	probe := &endpointProbe{
		dnsCache: make(map[string]*dnsResolution),
		lookupHost: func(_ context.Context, hostname string) ([]string, error) {
			lookups[hostname]++
			if hostname == "good.example" {
				return []string{"192.0.2.10"}, nil
			}
			return nil, errors.New("no such host")
		},
	}

	candidates := []endpointCandidate{
		{url: "https://good.example/api/users"},
		{url: "https://good.example/api/health"},
		{url: "https://bad.example/api/users"},
		{url: "https://bad.example/api/health"},
		{url: "http://127.0.0.1/status"},
	}
	filtered := probe.filterResolvableCandidates(candidates)
	got := make([]string, 0, len(filtered))
	for _, candidate := range filtered {
		got = append(got, candidate.url)
	}
	want := []string{
		"https://good.example/api/users",
		"https://good.example/api/health",
		"http://127.0.0.1/status",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolvable candidates mismatch\n got: %v\nwant: %v", got, want)
	}
	if lookups["good.example"] != 1 || lookups["bad.example"] != 1 {
		t.Fatalf("DNS results were not cached: %v", lookups)
	}
	if _, exists := lookups["127.0.0.1"]; exists {
		t.Fatalf("IP literal unexpectedly used DNS: %v", lookups)
	}
}

func TestExtractEndpointsSilentlyDropsDNSFailureDuringRequest(t *testing.T) {
	probe := &endpointProbe{
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &net.DNSError{
				Err:        "no such host",
				Name:       req.URL.Hostname(),
				IsNotFound: true,
			}
		})},
		lookupHost: func(_ context.Context, _ string) ([]string, error) {
			// Simulate DNS succeeding during the pre-check but failing when the
			// HTTP transport opens the connection.
			return []string{"192.0.2.10"}, nil
		},
		dnsCache: make(map[string]*dnsResolution),
	}
	opts := options{endpointProbe: probe}
	output := make(chan string, 2)
	errs := make(chan error, 2)

	extractEndpoints(opts, "app.js", []byte(`fetch("https://awards.example/restrict.html")`), output, errs)

	if len(output) != 0 {
		t.Fatalf("DNS-failed candidate unexpectedly produced %d endpoints", len(output))
	}
	if len(errs) != 0 {
		t.Fatalf("DNS-failed candidate unexpectedly produced an error: %v", <-errs)
	}
}

func TestExtractEndpointsProbesCandidatesConcurrently(t *testing.T) {
	var inFlight int32
	var maxInFlight int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := atomic.AddInt32(&inFlight, 1)
		for {
			observed := atomic.LoadInt32(&maxInFlight)
			if current <= observed || atomic.CompareAndSwapInt32(&maxInFlight, observed, current) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)

		if strings.HasPrefix(r.URL.Path, "/real/") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "not found")
	}))
	defer server.Close()

	const endpoints = 12
	var source strings.Builder
	for i := 0; i < endpoints; i++ {
		fmt.Fprintf(&source, "fetch(%q);\n", fmt.Sprintf("/real/%d", i))
	}

	opts := options{hostURL: server.URL, endpointConcurrency: endpoints}
	probe, err := newEndpointProbe(opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.endpointProbe = probe

	output := make(chan string, endpoints+1)
	errs := make(chan error, endpoints+1)
	extractEndpoints(opts, "app.js", []byte(source.String()), output, errs)
	close(output)
	close(errs)

	for err := range errs {
		t.Errorf("unexpected endpoint error: %v", err)
	}

	found := 0
	for range output {
		found++
	}
	if found != endpoints {
		t.Fatalf("found %d endpoints, want %d", found, endpoints)
	}
	if maxInFlight < 2 {
		t.Fatalf("expected concurrent probing, but max in-flight requests was %d", maxInFlight)
	}
}

func TestExtractEndpointsSilentlyDropsConnectionRefused(t *testing.T) {
	connectionRefused := &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}
	probe := &endpointProbe{
		client: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			// The host resolves (it's a literal IP) but nothing is
			// listening, so the connection is refused.
			return nil, connectionRefused
		})},
		lookupHost: func(_ context.Context, _ string) ([]string, error) {
			return []string{"127.0.0.1"}, nil
		},
		dnsCache: make(map[string]*dnsResolution),
	}
	opts := options{endpointProbe: probe}
	output := make(chan string, 2)
	errs := make(chan error, 2)

	extractEndpoints(opts, "app.js", []byte(`fetch("http://127.0.0.1:3000/restrict.html")`), output, errs)

	if len(output) != 0 {
		t.Fatalf("unreachable candidate unexpectedly produced %d endpoints", len(output))
	}
	if len(errs) != 0 {
		t.Fatalf("unreachable candidate unexpectedly produced an error: %v", <-errs)
	}
}

func TestResolvableEndpointURL(t *testing.T) {
	tests := map[string]bool{
		"https://example.com/users?id=1":     true,
		"https://example.com/EXPR/users":     false,
		"https://example.com/users/{id}":     false,
		"https://example.com/users/%7Bid%7D": false,
		"https://{tenant}.example.com/users": false,
		"/users":                             false,
		"ftp://example.com/users":            false,
		"https://example.com/bad%zz":         false,
	}
	for candidate, want := range tests {
		if got := isResolvableEndpointURL(candidate, "EXPR"); got != want {
			t.Errorf("isResolvableEndpointURL(%q) = %v, want %v", candidate, got, want)
		}
	}
}

func TestResponseStructureComparesShapeNotValues(t *testing.T) {
	firstHTML := responseStructure("text/html", []byte(`<main class="error"><h1>missing one</h1></main>`))
	secondHTML := responseStructure("text/html", []byte(`<main class="error"><h1>missing two</h1></main>`))
	otherHTML := responseStructure("text/html", []byte(`<main class="content"><p>found</p></main>`))
	if firstHTML != secondHTML || firstHTML == otherHTML {
		t.Fatalf("unexpected HTML structures: %q %q %q", firstHTML, secondHTML, otherHTML)
	}

	firstJSON := responseStructure("application/json", []byte(`{"error":"missing","path":"/one"}`), "/one")
	secondJSON := responseStructure("application/json", []byte(`{"error":"missing","path":"/two"}`), "/two")
	otherJSON := responseStructure("application/json", []byte(`{"users":[]}`))
	if firstJSON != secondJSON || firstJSON == otherJSON {
		t.Fatalf("unexpected JSON structures: %q %q %q", firstJSON, secondJSON, otherJSON)
	}

	validJSON := responseStructure("application/json", []byte(`{"error":"ok","path":"/two"}`), "/two")
	if firstJSON == validJSON {
		t.Fatalf("JSON fingerprints ignored semantic values: %q", firstJSON)
	}
}

func TestNewEndpointProbeRejectsInvalidHostURL(t *testing.T) {
	if _, err := newEndpointProbe(options{hostURL: "example.com"}); err == nil {
		t.Fatal("expected a relative --host-url to be rejected")
	}
	if _, err := newEndpointProbe(options{hostURL: "https://example.com/{tenant}"}); err == nil {
		t.Fatal("expected an unresolved --host-url to be rejected")
	}
}
