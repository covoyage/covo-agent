package integrations

import (
	"bytes"
	"strings"
	"testing"
)

func TestACPCommandExposesGenericHostOptions(t *testing.T) {
	cmd := NewACPCommand()
	if err := cmd.ParseFlags([]string{"--state-dir", "/private/acp-state", "--skills-dir", "/host/skills"}); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"state-dir", "skills-dir", "list-models"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("missing generic ACP flag %q", flag)
		}
	}
	if cmd.Flags().Lookup("owner-lock") != nil {
		t.Fatal("platform supervisor lock leaked into generic ACP CLI")
	}
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Run the ACP server") {
		t.Fatal("missing generic ACP help")
	}
}
