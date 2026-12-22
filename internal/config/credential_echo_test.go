// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

// A key pasted into api_key_env, where its variable's name belongs, must not
// come back in the error: callers log it.
func TestKeyPastedAsVariableNameIsNotEchoed(t *testing.T) {
	const pasted = "sk-not-a-variable-name"
	_, err := (Engine{APIKeyEnv: pasted}).APIKey()
	if err == nil {
		t.Fatal("a variable that is not set resolved")
	}
	if strings.Contains(err.Error(), pasted) {
		t.Fatalf("the error repeats the value: %v", err)
	}
	if !strings.Contains(err.Error(), "api_key_env") {
		t.Fatalf("the error does not name the setting: %v", err)
	}
}
