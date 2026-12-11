// Copyright 2026, Jamf Software LLC

package commands

import (
	"io"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Jamf-Concepts/jamf-cli/internal/httptransport"
)

func timeoutTestCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
	registerTimeoutFlags(cmd)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestResolveTimeouts(t *testing.T) {
	d := httptransport.Defaults()
	tests := []struct {
		name        string
		args        []string
		env         map[string]string
		wantRead    time.Duration
		wantWrite   time.Duration
		wantRetries int
		wantErr     bool
	}{
		{name: "defaults", wantRead: d.Read, wantWrite: d.Write, wantRetries: 2},
		{name: "flag raises both", args: []string{"--timeout", "300s"}, wantRead: 300 * time.Second, wantWrite: 300 * time.Second, wantRetries: 2},
		{name: "flag bare seconds", args: []string{"--timeout", "300"}, wantRead: 300 * time.Second, wantWrite: 300 * time.Second, wantRetries: 2},
		{name: "huge seconds refused", env: map[string]string{envTimeout: "99999999999999"}, wantErr: true},
		{name: "flag lowering keeps write", args: []string{"--timeout", "30s"}, wantRead: 30 * time.Second, wantWrite: d.Write, wantRetries: 2},
		{name: "env seconds", env: map[string]string{envTimeout: "240"}, wantRead: 240 * time.Second, wantWrite: 240 * time.Second, wantRetries: 2},
		{name: "env duration", env: map[string]string{envTimeout: "4m"}, wantRead: 4 * time.Minute, wantWrite: 4 * time.Minute, wantRetries: 2},
		{name: "flag beats env", args: []string{"--timeout", "60s"}, env: map[string]string{envTimeout: "600"}, wantRead: 60 * time.Second, wantWrite: d.Write, wantRetries: 2},
		{name: "retries off", args: []string{"--timeout-retries", "0"}, wantRead: d.Read, wantWrite: d.Write, wantRetries: 0},
		{name: "retries env", env: map[string]string{envTimeoutRetries: "4"}, wantRead: d.Read, wantWrite: d.Write, wantRetries: 4},
		{name: "retries flag beats env", args: []string{"--timeout-retries", "1"}, env: map[string]string{envTimeoutRetries: "4"}, wantRead: d.Read, wantWrite: d.Write, wantRetries: 1},
		{name: "too short", args: []string{"--timeout", "2s"}, wantErr: true},
		{name: "too long", env: map[string]string{envTimeout: "7200"}, wantErr: true},
		{name: "too many retries", args: []string{"--timeout-retries", "6"}, wantErr: true},
		{name: "negative retries", env: map[string]string{envTimeoutRetries: "-1"}, wantErr: true},
		{name: "env garbage", env: map[string]string{envTimeout: "soon"}, wantErr: true},
		{name: "retries env garbage", env: map[string]string{envTimeoutRetries: "many"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envTimeout, "")
			t.Setenv(envTimeoutRetries, "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := resolveTimeouts(timeoutTestCmd(t, tt.args...))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolved %+v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Read != tt.wantRead || got.Write != tt.wantWrite || got.Retries != tt.wantRetries {
				t.Errorf("got read=%v write=%v retries=%d, want read=%v write=%v retries=%d",
					got.Read, got.Write, got.Retries, tt.wantRead, tt.wantWrite, tt.wantRetries)
			}
		})
	}
}

func TestBadTimeoutEnvDoesNotBreakAuthFreeCommands(t *testing.T) {
	t.Setenv(envTimeout, "soon")
	for _, args := range [][]string{{"version"}, {"completion", "bash"}} {
		root := NewRootCmd("test", "abc123", "2024-01-01", "unknown")
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if err := root.Execute(); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}
