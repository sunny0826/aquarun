package main

import (
	"os"

	"github.com/sunny0826/aquarun/internal/aquarun"
)

func main() {
	os.Exit(aquarun.Main(os.Args[1:]))
}
