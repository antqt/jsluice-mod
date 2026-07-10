package main

import (
	"github.com/antqt/jsluice-mod/pkg/jsluice"
)

func format(opts options, filename string, source []byte, output chan string, errs chan error) {

	analyzer := jsluice.NewAnalyzer(source)

	formatted, err := analyzer.RootNode().Format()
	if err != nil {
		errs <- err
		return
	}

	output <- formatted
}
