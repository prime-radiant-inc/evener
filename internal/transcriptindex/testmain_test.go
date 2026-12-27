package transcriptindex

import (
	"flag"
	"fmt"
	"os"
	"testing"

	"primeradiant.com/evener/internal/devtool/shardrun"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if err := shardrun.ConfigureRunFile(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func TestMainAppliesTheShardRunFile(t *testing.T) {
	shardrun.RequireTestMainAppliesRunFile(t)
}
