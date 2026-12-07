package handler

import "testing"

func TestIsUnsafeWhilePrinting(t *testing.T) {
	for line, want := range map[string]bool{
		"G1 X10": true, "G01 X10": true, "g1x10": true, "N10 G28": true, "N10G28*42": true,
		"G2 X1 I1": true, "G28": true, "M112": true, "G92 E0": true, "M18": true, "M84": true, "(x) G28": true, "M502": true, "M420 S0.0": true,
		"M105": false, "M420 S1": false, "M220 S90": false, "G4 S1": false, "M117 G28": false,
	} {
		if got := isUnsafeWhilePrinting(line); got != want {
			t.Errorf("isUnsafeWhilePrinting(%q) = %v, want %v", line, got, want)
		}
	}
	if lines := normalizeGCodeLines("M105\rG28"); len(lines) != 2 {
		t.Errorf("bare CR must split lines, got %q", lines)
	}
}

func TestLauncherRejectsCmdMetacharacters(t *testing.T) {
	for dir, ok := range map[string]bool{
		`C:\ankerctl`: true, `D:\My Tools\ankerctl-1.0`: true, `\\nas\share\ankerctl`: true,
		`C:\a&calc`: false, `C:\a|b`: false, `C:\a^b`: false, `C:\%TEMP%`: false,
		`C:\a(b)`: false, `\\x&calc\share`: false, `relative\dir`: false,
	} {
		_, err := buildWindowsLauncherBat(dir)
		if (err == nil) != ok {
			t.Errorf("%q: err = %v, want ok=%v", dir, err, ok)
		}
	}
}

func TestMaskedSecrets(t *testing.T) {
	if maskSecret("") != "" || maskSecret("hunter2") != secretPlaceholder {
		t.Fatal("unexpected masking")
	}
	patch := map[string]any{"mqtt_password": secretPlaceholder, "mqtt_username": "u"}
	dropPlaceholder(patch, "mqtt_password")
	if _, ok := patch["mqtt_password"]; ok {
		t.Error("placeholder must not overwrite the stored secret")
	}
}
