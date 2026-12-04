package main

import (
	"fmt"
	"os"

	"github.com/teagramhq/teagram-server/tools/sqlport"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "check-pending-growth" {
		if len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: sqlport check-pending-growth <base-PENDING> <candidate-PENDING>")
			os.Exit(2)
		}
		if err := sqlport.CheckPendingGrowth(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: sqlport [check-pending-growth <base-PENDING> <candidate-PENDING>]")
		os.Exit(2)
	}
	if err := sqlport.GenerateFromCWD(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
