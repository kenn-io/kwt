package dashboard

import (
	"os"
	"testing"

	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestMain(m *testing.M) { os.Exit(cmdtest.Main(m)) }
