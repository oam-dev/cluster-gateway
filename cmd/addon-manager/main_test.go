package main

import (
	"bytes"
	"flag"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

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

	if strings.Contains(help, "legacy_stderr_threshold_behavior") {
		for _, line := range strings.Split(help, "\n") {
			if strings.Contains(line, "legacy_stderr_threshold_behavior") && strings.Contains(line, "default true") {
				t.Errorf("help still shows legacy_stderr_threshold_behavior default true: %s", line)
			}
		}
	}
	if !strings.Contains(help, "default INFO") {
		t.Errorf("help output does not show stderrthreshold default INFO:\n%s", help)
	}
}
