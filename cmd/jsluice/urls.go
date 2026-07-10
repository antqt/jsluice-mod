package main

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/antqt/jsluice-mod/pkg/jsluice"
)

func extractURLs(opts options, filename string, source []byte, output chan string, errs chan error) {

	var resolveURL *url.URL
	var err error
	if opts.resolvePaths != "" {
		resolveURL, err = url.Parse(opts.resolvePaths)
		if err != nil {
			errs <- err
			return
		}
	}

	seen := make(map[string]any, 0)

	for _, m := range analyzeURLs(opts, filename, source) {
		if resolveURL != nil {
			parsed, err := url.Parse(m.URL)
			if err == nil {
				m.URL = resolveURL.ResolveReference(parsed).String()
			}
		}

		if _, exists := seen[m.URL]; opts.unique && exists {
			continue
		}
		seen[m.URL] = struct{}{}

		j, err := json.Marshal(m)
		if err != nil {
			errs <- err
			continue
		}
		output <- fmt.Sprintf("%s", j)
	}
}

func analyzeURLs(opts options, filename string, source []byte) []*jsluice.URL {
	matches := make([]*jsluice.URL, 0)
	analyzer := jsluice.NewAnalyzer(source)
	for _, m := range analyzer.GetURLs() {
		if opts.ignoreStrings && m.Type == "stringLiteral" {
			continue
		}

		m.Filename = filename

		// remove any souce if we don't want to display it
		if !opts.includeSource {
			m.Source = ""
		}

		matches = append(matches, m)
	}
	return matches
}
