package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestManagedPolicyAbsentNeverUsesInheritedEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.env")
	t.Setenv(managedPolicyEnv, "1")
	rootOwner := func(os.FileInfo) bool { return true }
	if err := applyManagedRecipientPolicy(path, rootOwner); err == nil {
		t.Fatal("accepted inherited flag without the production policy file")
	}
	if err := os.Unsetenv(managedPolicyEnv); err != nil {
		t.Fatal(err)
	}
	if err := applyManagedRecipientPolicy(path, rootOwner); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv(managedPolicyEnv); set {
		t.Fatal("ordinary startup enabled the managed recipient flag")
	}
}

func TestManagedPolicyInstalledFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux regular-file permission and symlink semantics")
	}
	for _, tt := range []struct {
		name, content, env string
		mode              os.FileMode
		owned, present    bool
		symlink, accepted bool
	}{
		{name: "owned", content: managedPolicyContent, mode: 0o644, owned: true, accepted: true},
		{name: "matching explicit environment", content: managedPolicyContent, env: "1", mode: 0o644, owned: true, present: true, accepted: true},
		{name: "conflicting environment", content: managedPolicyContent, env: "0", mode: 0o644, owned: true, present: true},
		{name: "explicit empty environment", content: managedPolicyContent, mode: 0o644, owned: true, present: true},
		{name: "wrong byte", content: managedPolicyEnv + "=0\n", mode: 0o644, owned: true},
		{name: "additional data", content: managedPolicyContent + "OTHER=1\n", mode: 0o644, owned: true},
		{name: "user owned", content: managedPolicyContent, mode: 0o644},
		{name: "writable by other users", content: managedPolicyContent, mode: 0o666, owned: true},
		{name: "symlink", content: managedPolicyContent, mode: 0o644, owned: true, symlink: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(managedPolicyEnv, tt.env)
			if !tt.present {
				if err := os.Unsetenv(managedPolicyEnv); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "managed.env")
			if err := os.WriteFile(path, []byte(tt.content), tt.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tt.mode); err != nil {
				t.Fatal(err)
			}
			if tt.symlink {
				link := path + "-link"
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				path = link
			}
			err := applyManagedRecipientPolicy(path, func(os.FileInfo) bool { return tt.owned })
			if (err == nil) != tt.accepted {
				t.Fatalf("expected accepted=%t, got %v", tt.accepted, err)
			}
			value, present := os.LookupEnv(managedPolicyEnv)
			if tt.accepted {
				if !present || value != "1" {
					t.Fatal("accepted policy did not enable the exact managed recipient flag")
				}
			} else if value != tt.env || present != tt.present {
				t.Fatal("rejected policy modified the environment")
			}
		})
	}
}

func TestManagedPolicyIgnoresTestExecutable(t *testing.T) {
	t.Setenv(managedPolicyEnv, "test sentinel")
	if err := loadManagedRecipientPolicy(); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv(managedPolicyEnv); set {
		t.Fatal("nonproduction executable retained an inherited managed recipient flag")
	}
}
