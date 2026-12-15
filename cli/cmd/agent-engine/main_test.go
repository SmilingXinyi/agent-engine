package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunLoadsDotEnvFromCurrentDirectory(t *testing.T) {
	const fileVariable = "AGENT_ENGINE_DOTENV_TEST_FILE"
	const processVariable = "AGENT_ENGINE_DOTENV_TEST_PROCESS"
	for _, test := range []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{name: "current directory", content: fileVariable + "=current\n" + processVariable + "=file\n", want: "current"},
		{name: "missing file"},
		{name: "invalid syntax", content: fileVariable + "=current\n" + processVariable + "=\"unterminated\n", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			workspaceDir := t.TempDir()
			t.Setenv(processVariable, "process")
			t.Setenv(fileVariable, "")
			if err := os.Unsetenv(fileVariable); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workspaceDir, ".env"), []byte(fileVariable+"=workspace\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if test.content != "" {
				if err := os.WriteFile(".env", []byte(test.content), 0600); err != nil {
					t.Fatal(err)
				}
			}

			err := run([]string{"init", workspaceDir})
			if test.wantErr {
				if err == nil || err.Error() != "invalid .env syntax" {
					t.Fatalf("expected dotenv syntax error, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if value := os.Getenv(fileVariable); value != test.want {
				t.Fatalf("value from .env = %q, want %q", value, test.want)
			}
			if value := os.Getenv(processVariable); value != "process" {
				t.Fatalf("existing environment value changed to %q", value)
			}
		})
	}
}
