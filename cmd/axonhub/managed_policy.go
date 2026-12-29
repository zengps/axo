package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

const (
	managedPolicyExecutable = "/opt/axo/axo-linux-arm64"
	managedPolicyFile       = "/etc/axo/managed-recipient-policy.env"
	managedPolicyEnv        = "AXO_MANAGED_RECIPIENTS"
	managedPolicyContent    = managedPolicyEnv + "=1\n"
)

// Read host policy only for the installed cloud gateway, never for developer
// binaries, desktops or backup/restore commands. Do not source an env script.
func loadManagedRecipientPolicy() error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		return os.Unsetenv(managedPolicyEnv)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("identify AXO executable: %w", err)
	}
	if exe != managedPolicyExecutable {
		return os.Unsetenv(managedPolicyEnv)
	}
	return applyManagedRecipientPolicy(managedPolicyFile, policyOwnerIsRoot)
}

func applyManagedRecipientPolicy(path string, ownerIsRoot func(os.FileInfo) bool) error {
	value, inherited := os.LookupEnv(managedPolicyEnv)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if inherited {
			return errors.New("managed recipient environment requires the cloud policy file")
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect managed recipient policy: %w", err)
	}
	if info.Mode() != 0o644 || !ownerIsRoot(info) || info.Size() != int64(len(managedPolicyContent)) {
		return errors.New("managed recipient policy must be a root-owned regular 0644 file with the expected contents")
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open managed recipient policy: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect open managed recipient policy: %w", err)
	}
	if !os.SameFile(info, opened) || opened.Mode() != 0o644 || !ownerIsRoot(opened) {
		return errors.New("managed recipient policy changed during startup")
	}
	var data [len(managedPolicyContent) + 1]byte
	n, err := io.ReadFull(file, data[:])
	if !errors.Is(err, io.ErrUnexpectedEOF) || n != len(managedPolicyContent) || string(data[:n]) != managedPolicyContent {
		return errors.New("unrecognized managed recipient policy contents")
	}
	if inherited && value != "1" {
		return errors.New("managed recipient environment conflicts with the cloud policy file")
	}
	return os.Setenv(managedPolicyEnv, "1")
}
