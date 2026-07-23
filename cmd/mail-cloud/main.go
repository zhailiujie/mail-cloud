package main

import (
	"flag"
	"fmt"
	"os"

	"mail-cloud/internal/app"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", "", "path to config.toml (default: ./config.toml)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	path := app.ResolveConfigPath(*cfgPath)
	if err := app.Run(path); err != nil {
		fmt.Fprintf(os.Stderr, "mail-cloud: %v\n", err)
		os.Exit(1)
	}
}
