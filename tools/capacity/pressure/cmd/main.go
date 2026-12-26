package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/go-pantheon/roma/tools/capacity/pressure"
)

func main() {
	r, err := pressure.Run()
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(r)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
