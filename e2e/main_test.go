//go:build e2e

package e2e_test

import (
	"os"
	"testing"

	"github.com/aaronl1011/letterbox/e2e"
)

func TestMain(m *testing.M) { os.Exit(e2e.Main(m)) }
