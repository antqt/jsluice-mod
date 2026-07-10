package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/antqt/jsluice-mod/pkg/jsluice"
	"golang.org/x/net/html"
)

const maxEndpointProbeBody = 4 << 20

const endpointDNSLookupTimeout = 3 * time.Second

var errEndpointHostDoesNotResolve = errors.New("endpoint hostname does not resolve")

type dnsResolution struct {
	done       chan struct{}
	resolvable bool
}

type endpointResponseSignature struct {
	status    int
	body      string
	redirects string
}

type endpointNotFoundResolution struct {
	done      chan struct{}
	signature endpointResponseSignature
	err       error
}

type endpointRedirect struct {
	status int
	target string
}

type endpointRedirectTrace struct {
	redirects []endpointRedirect
}

type endpointRedirectTraceKey struct{}

type endpointProbe struct {
	client  *http.Client
	cookie  string
	headers []string
	hostURL *url.URL

	lookupHost func(context.Context, string) ([]string, error)
	dnsMu      sync.Mutex
	dnsCache   map[string]*dnsResolution

	notFoundMu    sync.Mutex
	notFoundCache map[string]*endpointNotFoundResolution
}

type endpointCandidate struct {
	match        *jsluice.URL
	url          string
	notFoundURLs []string
}

type endpointOutput struct {
	*jsluice.URL
	OriginalURL string `json:"originalUrl"`
	StatusCode  int    `json:"statusCode"`
}

func newEndpointProbe(opts options) (*endpointProbe, error) {
	p := &endpointProbe{
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: captureEndpointRedirect,
		},
		cookie:        opts.cookie,
		headers:       append([]string(nil), opts.headers...),
		lookupHost:    net.DefaultResolver.LookupHost,
		dnsCache:      make(map[string]*dnsResolution),
		notFoundCache: make(map[string]*endpointNotFoundResolution),
	}

	if opts.certCheck {
		p.client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		}
	}

	if opts.hostURL == "" {
		return p, nil
	}

	hostURL, err := url.Parse(opts.hostURL)
	if err != nil {
		return nil, err
	}
	hostURL.Scheme = strings.ToLower(hostURL.Scheme)
	if hostURL.Host == "" || (hostURL.Scheme != "http" && hostURL.Scheme != "https") {
		return nil, fmt.Errorf("must be an absolute HTTP(S) URL")
	}
	if !isResolvableEndpointURL(hostURL.String(), endpointPlaceholder(opts)) {
		return nil, fmt.Errorf("must not contain unresolved expressions or template placeholders")
	}
	hostURL.Fragment = ""
	p.hostURL = hostURL
	return p, nil
}

func (p *endpointProbe) prepareNotFoundFingerprint(notFoundURL string) (endpointResponseSignature, error) {
	p.notFoundMu.Lock()
	if p.notFoundCache == nil {
		p.notFoundCache = make(map[string]*endpointNotFoundResolution)
	}
	if cached, exists := p.notFoundCache[notFoundURL]; exists {
		p.notFoundMu.Unlock()
		<-cached.done
		return cached.signature, cached.err
	}
	resolution := &endpointNotFoundResolution{done: make(chan struct{})}
	p.notFoundCache[notFoundURL] = resolution
	p.notFoundMu.Unlock()

	if !p.hostResolves(notFoundURL) {
		u, _ := url.Parse(notFoundURL)
		resolution.err = fmt.Errorf("%w: %q", errEndpointHostDoesNotResolve, u.Hostname())
	} else {
		_, resolution.signature, resolution.err = p.request(notFoundURL)
	}

	p.notFoundMu.Lock()
	close(resolution.done)
	p.notFoundMu.Unlock()
	return resolution.signature, resolution.err
}

func (p *endpointProbe) request(target string) (int, endpointResponseSignature, error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return 0, endpointResponseSignature{}, err
	}
	applyRequestOptions(req, p.cookie, p.headers)
	originalPath := req.URL.Path
	originalEscapedPath := req.URL.EscapedPath()
	redirectTrace := &endpointRedirectTrace{}
	req = req.WithContext(context.WithValue(req.Context(), endpointRedirectTraceKey{}, redirectTrace))

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, endpointResponseSignature{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEndpointProbeBody))
	if err != nil {
		return 0, endpointResponseSignature{}, err
	}

	return resp.StatusCode, endpointResponseSignature{
		status:    resp.StatusCode,
		body:      responseStructure(resp.Header.Get("Content-Type"), body, originalPath),
		redirects: redirectTrace.signature(originalEscapedPath),
	}, nil
}

func (p *endpointProbe) check(target string, notFoundURLs []string) (int, bool, error) {
	notFoundSignatures := make([]endpointResponseSignature, 0, len(notFoundURLs))
	for _, notFoundURL := range notFoundURLs {
		signature, err := p.prepareNotFoundFingerprint(notFoundURL)
		if err != nil {
			return 0, false, fmt.Errorf("checking not-found signature %s: %w", notFoundURL, err)
		}
		notFoundSignatures = append(notFoundSignatures, signature)
	}
	status, signature, err := p.request(target)
	if err != nil {
		return 0, false, err
	}

	if status == http.StatusNotFound || status == http.StatusGone {
		return status, false, nil
	}
	for _, notFoundSignature := range notFoundSignatures {
		if notFoundSignature.redirects != "" && signature.redirects == notFoundSignature.redirects {
			return status, false, nil
		}
		if notFoundSignature.body != "" && signature.body == notFoundSignature.body &&
			(signature.body != "empty" || signature.status == notFoundSignature.status) {
			return status, false, nil
		}
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return status, true, nil
	}

	return status, true, nil
}

func captureEndpointRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	trace, _ := via[0].Context().Value(endpointRedirectTraceKey{}).(*endpointRedirectTrace)
	if trace == nil {
		return nil
	}
	status := 0
	if req.Response != nil {
		status = req.Response.StatusCode
	}
	target := req.URL.EscapedPath()
	if target == "" {
		target = "/"
	}
	if req.URL.RawQuery != "" {
		target += "?" + req.URL.RawQuery
	}
	trace.redirects = append(trace.redirects, endpointRedirect{status: status, target: target})
	return nil
}

func (trace *endpointRedirectTrace) signature(originalPath string) string {
	if trace == nil || len(trace.redirects) == 0 {
		return ""
	}
	var signature strings.Builder
	for _, redirect := range trace.redirects {
		target := redirect.target
		if originalPath != "" {
			target = strings.ReplaceAll(target, originalPath, "{PATH}")
			target = strings.ReplaceAll(target, url.QueryEscape(originalPath), "{PATH}")
		}
		fmt.Fprintf(&signature, "%d:%s\n", redirect.status, target)
	}
	return signature.String()
}

func extractEndpoints(opts options, filename string, source []byte, output chan string, errs chan error) {
	probe := opts.endpointProbe
	if probe == nil {
		var err error
		probe, err = newEndpointProbe(opts)
		if err != nil {
			errs <- err
			return
		}
	}

	candidates := probe.filterResolvableCandidates(buildEndpointCandidates(opts, filename, source, probe.hostURL))

	// Endpoint probing is network-bound: each candidate issues one or
	// more HTTP requests (plus, when needed, a not-found fingerprint
	// request), each of which can block for up to the client timeout.
	// Probe candidates concurrently with a bounded worker pool so a file
	// with many endpoints isn't limited to one request at a time. The
	// probe's DNS and not-found caches are already safe for concurrent
	// use, and candidates sharing a base single-flight their shared
	// not-found fingerprint.
	concurrency := opts.endpointConcurrency
	if concurrency < 1 {
		concurrency = 1
	}

	seen := make(map[string]struct{}, len(candidates))
	tokens := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for _, candidate := range candidates {
		if _, exists := seen[candidate.url]; exists {
			continue
		}
		seen[candidate.url] = struct{}{}

		tokens <- struct{}{}
		wg.Add(1)
		go func(candidate endpointCandidate) {
			defer wg.Done()
			defer func() { <-tokens }()
			probe.probeCandidate(candidate, output, errs)
		}(candidate)
	}

	wg.Wait()
}

// probeCandidate checks a single endpoint candidate and, if it looks like
// a real endpoint, writes the encoded result to output. Errors that mean
// the candidate simply isn't reachable are dropped; anything else is sent
// to errs. It is safe to call concurrently.
func (p *endpointProbe) probeCandidate(candidate endpointCandidate, output chan string, errs chan error) {
	status, endpoint, err := p.check(candidate.url, candidate.notFoundURLs)
	if err != nil {
		if isEndpointUnreachable(err) {
			return
		}
		errs <- fmt.Errorf("checking endpoint %s: %w", candidate.url, err)
		return
	}
	if !endpoint {
		return
	}

	match := *candidate.match
	originalURL := match.URL
	match.URL = candidate.url
	encoded, err := json.Marshal(endpointOutput{
		URL:         &match,
		OriginalURL: originalURL,
		StatusCode:  status,
	})
	if err != nil {
		errs <- err
		return
	}
	output <- string(encoded)
}

// isEndpointUnreachable reports whether err means the candidate is simply
// not a live endpoint (the host does not resolve, or it resolves but we
// cannot establish a connection) rather than an unexpected error worth
// surfacing. Such candidates are skipped quietly, the same way DNS
// failures always have been.
func isEndpointUnreachable(err error) bool {
	if errors.Is(err, errEndpointHostDoesNotResolve) {
		return true
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	// Host resolved but the connection could not be established:
	// nothing listening (refused), or the host/network is unreachable.
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}

	// Dial/connection timeouts (e.g. a filtered port) are treated the
	// same way: the endpoint isn't reachable, so there's nothing to report.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	return false
}

func (p *endpointProbe) filterResolvableCandidates(candidates []endpointCandidate) []endpointCandidate {
	resolvable := make([]endpointCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if p.hostResolves(candidate.url) {
			resolvable = append(resolvable, candidate)
		}
	}
	return resolvable
}

func (p *endpointProbe) hostResolves(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	hostname := strings.ToLower(u.Hostname())
	if net.ParseIP(hostname) != nil {
		return true
	}

	p.dnsMu.Lock()
	if p.dnsCache == nil {
		p.dnsCache = make(map[string]*dnsResolution)
	}
	if cached, exists := p.dnsCache[hostname]; exists {
		p.dnsMu.Unlock()
		<-cached.done
		return cached.resolvable
	}
	resolution := &dnsResolution{done: make(chan struct{})}
	p.dnsCache[hostname] = resolution
	p.dnsMu.Unlock()

	lookupHost := p.lookupHost
	if lookupHost == nil {
		lookupHost = net.DefaultResolver.LookupHost
	}
	ctx, cancel := context.WithTimeout(context.Background(), endpointDNSLookupTimeout)
	addresses, lookupErr := lookupHost(ctx, hostname)
	cancel()

	p.dnsMu.Lock()
	resolution.resolvable = lookupErr == nil && len(addresses) > 0
	close(resolution.done)
	p.dnsMu.Unlock()
	return resolution.resolvable
}

func buildEndpointCandidates(opts options, filename string, source []byte, fallback *url.URL) []endpointCandidate {
	matches := analyzeURLs(opts, filename, source)
	bases := make([]*url.URL, 0)
	relative := make([]*jsluice.URL, 0)
	direct := make([]endpointCandidate, 0)
	defaultScheme := "https"
	if fallback != nil {
		defaultScheme = fallback.Scheme
	}
	placeholder := endpointPlaceholder(opts)

	for _, match := range matches {
		if hasUnresolvedEndpointValue(match.URL, placeholder) {
			continue
		}
		hosted, ok := hostedURL(match.URL, defaultScheme)
		if ok {
			if hasPathExtension(hosted) {
				base := *hosted
				base.Path = ""
				base.RawPath = ""
				base.RawQuery = ""
				base.ForceQuery = false
				base.Fragment = ""
				notFoundURL, err := joinEndpointURL(&base, "/not-exist-path")
				if err != nil {
					continue
				}
				direct = append(direct, endpointCandidate{
					match:        match,
					url:          hosted.String(),
					notFoundURLs: []string{notFoundURL},
				})
				bases = appendURLIfMissing(bases, &base)
			} else {
				hosted.RawQuery = ""
				hosted.ForceQuery = false
				hosted.Fragment = ""
				bases = appendURLIfMissing(bases, hosted)
			}
			continue
		}

		if strings.HasPrefix(match.URL, "/") && !strings.HasPrefix(match.URL, "//") {
			relative = append(relative, match)
		}
	}

	if len(bases) == 0 && fallback != nil {
		base := *fallback
		base.RawQuery = ""
		base.ForceQuery = false
		base.Fragment = ""
		bases = append(bases, &base)
	}

	candidates := append([]endpointCandidate(nil), direct...)
	for _, match := range relative {
		for _, base := range bases {
			resolved, err := joinEndpointURL(base, match.URL)
			if err != nil {
				continue
			}
			notFoundURL, err := joinEndpointURL(base, "/not-exist-path")
			if err != nil {
				continue
			}
			candidates = append(candidates, endpointCandidate{
				match:        match,
				url:          resolved,
				notFoundURLs: []string{notFoundURL},
			})
		}
	}

	unique := make([]endpointCandidate, 0, len(candidates))
	seen := make(map[string]int, len(candidates))
	for _, candidate := range candidates {
		if !isResolvableEndpointURL(candidate.url, placeholder) {
			continue
		}
		if index, exists := seen[candidate.url]; exists {
			for _, notFoundURL := range candidate.notFoundURLs {
				unique[index].notFoundURLs = appendStringIfMissing(unique[index].notFoundURLs, notFoundURL)
			}
			continue
		}
		seen[candidate.url] = len(unique)
		unique = append(unique, candidate)
	}
	return unique
}

func appendStringIfMissing(values []string, candidate string) []string {
	for _, value := range values {
		if value == candidate {
			return values
		}
	}
	return append(values, candidate)
}

func endpointPlaceholder(opts options) string {
	if opts.placeholder != "" {
		return opts.placeholder
	}
	return jsluice.ExpressionPlaceholder
}

func hasUnresolvedEndpointValue(raw, placeholder string) bool {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return true
	}
	if placeholder != "" && strings.Contains(decoded, placeholder) {
		return true
	}
	return strings.ContainsAny(decoded, "{}")
}

func isResolvableEndpointURL(raw, placeholder string) bool {
	if hasUnresolvedEndpointValue(raw, placeholder) {
		return false
	}
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil || req.URL.Host == "" {
		return false
	}
	scheme := strings.ToLower(req.URL.Scheme)
	return scheme == "http" || scheme == "https"
}

func hostedURL(raw, defaultScheme string) (*url.URL, bool) {
	if strings.HasPrefix(raw, "//") {
		raw = defaultScheme + ":" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, false
	}
	u.Fragment = ""
	return u, true
}

func hasPathExtension(u *url.URL) bool {
	name := path.Base(strings.TrimSuffix(u.Path, "/"))
	extension := path.Ext(name)
	if extension == "" || extension == name || len(extension) > 16 {
		return false
	}
	for _, r := range extension[1:] {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func appendURLIfMissing(urls []*url.URL, candidate *url.URL) []*url.URL {
	for _, existing := range urls {
		if existing.String() == candidate.String() {
			return urls
		}
	}
	copy := *candidate
	return append(urls, &copy)
}

func joinEndpointURL(base *url.URL, relative string) (string, error) {
	reference, err := url.Parse(relative)
	if err != nil {
		return "", err
	}
	joined := *base
	joined.Path = strings.TrimRight(base.Path, "/") + "/" + strings.TrimLeft(reference.Path, "/")
	joined.RawPath = ""
	joined.RawQuery = reference.RawQuery
	joined.ForceQuery = reference.ForceQuery
	joined.Fragment = ""
	return joined.String(), nil
}

func responseStructure(contentType string, body []byte, requestPath ...string) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "empty"
	}

	var value any
	if strings.Contains(strings.ToLower(contentType), "json") || json.Valid(trimmed) {
		if json.Unmarshal(trimmed, &value) == nil {
			pathValue := ""
			if len(requestPath) > 0 {
				pathValue = requestPath[0]
			}
			normalized, err := json.Marshal(normalizeJSONFingerprint(value, pathValue))
			if err == nil {
				return "json:" + string(normalized)
			}
		}
	}

	if strings.Contains(strings.ToLower(contentType), "html") || trimmed[0] == '<' {
		if document, err := html.Parse(bytes.NewReader(trimmed)); err == nil {
			var structure strings.Builder
			appendHTMLStructure(&structure, document)
			return "html:" + structure.String()
		}
	}

	text := string(trimmed)
	if len(requestPath) > 0 && requestPath[0] != "" {
		text = strings.ReplaceAll(text, requestPath[0], "{PATH}")
	}
	return "text:" + strings.Join(strings.Fields(text), " ")
}

func normalizeJSONFingerprint(value any, requestPath string) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, item := range typed {
			normalized[key] = normalizeJSONFingerprint(item, requestPath)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for i, item := range typed {
			normalized[i] = normalizeJSONFingerprint(item, requestPath)
		}
		return normalized
	case string:
		if requestPath != "" {
			return strings.ReplaceAll(typed, requestPath, "{PATH}")
		}
		return typed
	default:
		return value
	}
}

func appendHTMLStructure(out *strings.Builder, node *html.Node) {
	if node.Type == html.ElementNode {
		out.WriteByte('<')
		out.WriteString(node.Data)

		attributes := make([]string, 0, len(node.Attr))
		for _, attribute := range node.Attr {
			value := ""
			if attribute.Key == "class" {
				classes := strings.Fields(attribute.Val)
				sort.Strings(classes)
				value = "=" + strings.Join(classes, ".")
			} else if attribute.Key == "id" || attribute.Key == "role" {
				value = "=" + attribute.Val
			}
			attributes = append(attributes, attribute.Key+value)
		}
		sort.Strings(attributes)
		for _, attribute := range attributes {
			out.WriteByte(' ')
			out.WriteString(attribute)
		}
		out.WriteByte('>')
	}

	for child := node.FirstChild; child != nil; child = child.NextSibling {
		appendHTMLStructure(out, child)
	}

	if node.Type == html.ElementNode {
		out.WriteString("</")
		out.WriteString(node.Data)
		out.WriteByte('>')
	}
}

func applyRequestOptions(req *http.Request, cookie string, headers []string) {
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for _, header := range headers {
		parts := strings.SplitN(header, ":", 2)
		if len(parts) == 2 {
			req.Header.Set(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]))
		}
	}
}
