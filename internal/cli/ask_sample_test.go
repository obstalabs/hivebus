package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// WO-490@v1: `ask` with nowhere to send is an error, and an offline sample never reads as a delivered answer.

// WO-490@v1: runs ask once and returns what it printed
func askOnce(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRootCommand()
	var out bytes.Buffer
	root.SetArgs(append([]string{"ask", "--to", "workledger/agent", "--type", "canonical_repo"}, args...))
	root.SetIn(strings.NewReader("which workledger checkout is canonical?"))
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	err := root.Execute()
	return out.String(), err
}

// WO-490@v1: ask with nowhere to send is an error
func TestAskWithNowhereToSendIsAnError(t *testing.T) {
	printed, err := askOnce(t)
	if err == nil || !strings.Contains(err.Error(), "--server") || !strings.Contains(err.Error(), "--offline") {
		t.Errorf("err = %v, want one that names --server and --offline", err)
	}
	if printed != "" {
		t.Errorf("printed %.300s, want nothing", printed)
	}
}

// WO-490@v1: an offline sample says it is one
func TestAnOfflineSampleSaysItIsOne(t *testing.T) {
	printed, err := askOnce(t, "--offline")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Sample         bool   `json:"sample"`
		Delivered      bool   `json:"delivered"`
		Answers        int    `json:"answers"`
		ResponseStatus string `json:"response_status"`
	}
	if err := json.Unmarshal([]byte(printed), &sample); err != nil {
		t.Fatal(err)
	}
	if !sample.Sample || sample.Delivered || sample.Answers != 0 || sample.ResponseStatus != "sample" {
		t.Errorf("sample=%v delivered=%v answers=%d status=%q", sample.Sample, sample.Delivered, sample.Answers,
			sample.ResponseStatus)
	}
	if !strings.Contains(printed, "nothing was sent") || strings.Contains(printed, "warm context responds") {
		t.Errorf("the sample answer reads as a real one: %.600s", printed)
	}
}
