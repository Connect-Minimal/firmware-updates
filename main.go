// Command minimal-firmware-updates serves the PCL extension over standard input and output.
package main

import (
	"io"
	"log"
	"os"

	"firmware-updates.connect-minimal.nebhale.com/internal/firmware"
)

type stdio struct {
	io.ReadCloser
	io.Writer
}

func main() {
	if err := firmware.Serve(stdio{os.Stdin, os.Stdout}); err != nil {
		log.Fatal(err)
	}
}
