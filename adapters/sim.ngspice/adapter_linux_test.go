package ngspice

import (
	"embed"
	"github.com/many-question/seancer/adapters/internal/adaptertest"
	"testing"
)

//go:embed manifest.json pdks.example.json run.py test_adapter.py testdata/mock_ngspice.py
var files embed.FS

func TestAdapter(t *testing.T) {
	inputs := map[string]string{"netlist": "* test"}
	adaptertest.Loopback(t, files, "testdata/mock_ngspice.py", []adaptertest.Case{
		{Mode: "call", Inputs: inputs, Verdict: "none", Files: []string{"raw.tar.gz"}},
		{Mode: "batch", Inputs: inputs, Verdict: "none", Files: []string{"raw.tar.gz"}},
		{Mode: "call", Inputs: map[string]string{"netlist": "Fatal error"}, Exit: 1},
	})
}
