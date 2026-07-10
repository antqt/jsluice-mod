package main

import (
	"encoding/json"
	"fmt"

	"github.com/antqt/jsluice-mod/pkg/jsluice"
)

func extractPageParams(opts options, filename string, source []byte, output chan string, errs chan error) {
	analyzer := jsluice.NewAnalyzer(source)

	for _, match := range analyzer.GetPageParams() {
		match.Filename = filename

		j, err := json.Marshal(match)
		if err != nil {
			errs <- err
			continue
		}
		output <- fmt.Sprintf("%s", j)
	}
}
