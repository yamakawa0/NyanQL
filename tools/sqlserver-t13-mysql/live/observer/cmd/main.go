package main

import (
	"os"

	"NyanQL/tools/sqlserver-t13-mysql/live/observer"
)

func main() {
	if observer.Serve(os.Stdin, os.Stdout, observer.Open) != nil {
		os.Exit(1)
	}
}
