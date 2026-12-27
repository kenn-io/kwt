package maintain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/maintenance"
	"go.kenn.io/kwt/service"
)

func TestReportsAndFailuresAreSafeToPrint(t *testing.T) {
	doctor := renderDoctorHuman(maintenance.Report{Summary: maintenance.Summary{Findings: 1, ManualFindings: 1}, Repositories: []maintenance.RepositoryReport{{
		Root:     "/repo",
		Findings: []maintenance.Finding{{Path: "/w/" + cmdtest.DeceptiveName, Message: cmdtest.DeceptiveName}},
	}}}, doctorRenderOptions{Width: 100})
	cmd, _, failure := cmdtest.NewCommand()
	require.Error(t, cli.WriteFailure(cmd, service.Descriptor{Code: service.Internal, Message: cmdtest.DeceptiveName}, 1, false, "open"))
	for _, output := range []string{doctor, failure.String()} {
		assert.Contains(t, output, `topic\x9b2J\u202egnp`)
		assert.NotContains(t, output, "\u009b")
		assert.NotContains(t, output, "\u202e")
	}
}
