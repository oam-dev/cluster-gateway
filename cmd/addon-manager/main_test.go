package main

import (
	"bytes"
	"flag"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

func flagHelpSection(help, name string) string {
	lines := strings.Split(help, "\n")
	prefix := "  -" + name
	var section []string
	inSection := false
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) &&
			(len(line) == len(prefix) || line[len(prefix)] == ' ' || line[len(prefix)] == '=') {
			inSection = true
			section = append(section, line)
			continue
		}
		if inSection {
			if strings.HasPrefix(line, "  -") {
				break
			}
			section = append(section, line)
		}
	}
	return strings.Join(section, "\n")
}

func TestConfigureKlogFlagDefaultsUpdatesDefValueAndHelp(t *testing.T) {
	fs := flag.NewFlagSet("addon-manager", flag.ContinueOnError)
	klog.InitFlags(fs)
	configureKlogFlagDefaults(fs)

	tests := []struct {
		name       string
		wantValue  string
		wantDefVal string
	}{
		{
			name:       "legacy_stderr_threshold_behavior",
			wantValue:  "false",
			wantDefVal: "false",
		},
		{
			name: "stderrthreshold",
			// klog formats severity INFO as "0" via severity.String().
			wantValue:  "0",
			wantDefVal: "INFO",
		},
	}
	for _, tc := range tests {
		f := fs.Lookup(tc.name)
		if f == nil {
			t.Fatalf("flag %q not registered", tc.name)
		}
		if got := f.Value.String(); got != tc.wantValue {
			t.Errorf("flag %q Value = %q, want %q", tc.name, got, tc.wantValue)
		}
		if got := f.DefValue; got != tc.wantDefVal {
			t.Errorf("flag %q DefValue = %q, want %q", tc.name, got, tc.wantDefVal)
		}
	}

	var buf bytes.Buffer
	fs.SetOutput(&buf)
	fs.PrintDefaults()
	help := buf.String()

	legacySection := flagHelpSection(help, "legacy_stderr_threshold_behavior")
	if legacySection == "" {
		t.Fatalf("help output missing legacy_stderr_threshold_behavior section:\n%s", help)
	}
	if strings.Contains(legacySection, "default true") {
		t.Errorf("legacy_stderr_threshold_behavior help section still shows default true:\n%s", legacySection)
	}

	threshSection := flagHelpSection(help, "stderrthreshold")
	if !strings.Contains(threshSection, "default INFO") || strings.Contains(threshSection, "default ERROR") {
		t.Errorf("stderrthreshold help section = %q, want default INFO without default ERROR", threshSection)
	}
}
