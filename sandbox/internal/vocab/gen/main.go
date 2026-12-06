// Command gen writes the prototype vocabulary file the work image carries: go generate ./sandbox.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/ouroboric-dev/gleipnir/sandbox/internal/vocab"
)

func main() {
	out := flag.String("o", "assets/prototype-vocabulary.json", "the file to write")
	flag.Parse()
	b, err := vocab.JSON()
	if err == nil {
		err = os.WriteFile(*out, b, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}
