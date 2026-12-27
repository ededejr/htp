package main

import (
	"io"
	"log"

	"github.com/ededejr/htp/cmd"
)

func main() {
	// net/http can log unsolicited bytes outside the CLI's diagnostics.
	log.SetOutput(io.Discard)
	cmd.Execute()
}
