package lvs

import (
	"embed"
	"github.com/many-question/seancer/adapters/internal/adaptertest"
	"testing"
)

//go:embed manifest.json pdks.example.json run.py test_adapter.py testdata/mock_pa_verify.py
var files embed.FS

func TestAdapter(t *testing.T) {
	inputs := map[string]string{"layout": "layout", "schematic": "schematic"}
	expected := []string{"lvs.json", "lvs.lvsdb", "extracted.cir"}
	adaptertest.Loopback(t, files, "testdata/mock_pa_verify.py", []adaptertest.Case{
		{Mode: "call", Top: "TOP", Inputs: inputs, Verdict: "pass", Files: expected},
		{Mode: "batch", Top: "FAIL", Inputs: inputs, Verdict: "fail", Exit: 7, Files: expected},
		{Mode: "call", Top: "ERROR", Inputs: inputs, Exit: 1},
	})
}
