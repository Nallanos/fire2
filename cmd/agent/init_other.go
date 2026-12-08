//go:build !linux

package main

import (
	"log/slog"
	"os"
)

func runInit() {
	slog.Error("running as init needs Linux")
	os.Exit(1)
}
