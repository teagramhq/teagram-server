package main

import (
	"fmt"
	"os"

	"github.com/teagramhq/teagram-server/tools/sqlport"
)

func main() {
	if err := sqlport.GenerateFromCWD(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
