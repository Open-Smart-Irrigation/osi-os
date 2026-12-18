//go:build linux

package provision

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestCredentialRootOwnership checks the production ownership policy with a
// real root:root identity. It needs an effective uid of 0, so the Builder runs
// it by name inside a contained root user namespace and treats a skip or a
// missing run as an unexecuted check. It is deliberately not matched by the
// ^TestCredentials filter. It changes no host ownership: every object is
// created inside the test's own temp directory.
//
// A user namespace with one mapped id cannot create files owned by a second
// user, so the foreign-owner refusal is exercised only against the policy
// (root-owned objects are refused when the policy expects another owner); the
// target-file owner check itself needs a namespace with two mapped ids.
func TestCredentialRootOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("TestCredentialRootOwnership needs an effective uid of 0; run it in a contained root user namespace")
	}
	ctx := context.Background()
	newRoot := func(t *testing.T, mode Mode) *credFixture {
		f := newCredFixture(t, mode)
		pol := productionFSPolicy()
		pol.AncestorUIDs = ancestorOwners(t, f.root)
		f.pol = pol
		return f
	}
	statOf := func(t *testing.T, p string) *syscall.Stat_t {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		return fi.Sys().(*syscall.Stat_t)
	}
	t.Run("production policy accepts root-owned objects and publishes root:root 0600", func(t *testing.T) {
		f := newRoot(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
		if err := os.Chown(f.target, 0, 0); err != nil {
			t.Fatalf("chown to root: %v", err)
		}
		s := f.mustOpen()
		f.mustPrepare(s)
		if kind, err := s.publish(ctx, credentialPublishInput{}); err != nil || kind != "rename" {
			t.Fatalf("publish = %q, %v, want rename", kind, err)
		}
		for _, p := range []string{f.target, filepath.Join(f.workDir, "mint.claim"), filepath.Join(f.workDir, "mint.candidate")} {
			st := statOf(t, p)
			if st.Uid != 0 || st.Gid != 0 || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
				t.Fatalf("a published or recovery file is not a single-link root:root 0600 file")
			}
		}
		wantEntries(t, f.targetDir, ".chirpstack.env")
		requireBytes(t, f.target, []byte(importWant()))
	})
	t.Run("fresh publishes root:root 0600 through link", func(t *testing.T) {
		f := newRoot(t, ModeFresh)
		s := f.mustOpen()
		f.mustPrepare(s)
		if kind, err := s.publish(ctx, freshInput()); err != nil || kind != "link" {
			t.Fatalf("publish = %q, %v, want link", kind, err)
		}
		st := statOf(t, f.target)
		if st.Uid != 0 || st.Gid != 0 || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
			t.Fatal("the fresh file is not a single-link root:root 0600 file")
		}
		wantEntries(t, f.targetDir, ".chirpstack.env")
	})
	t.Run("a root-owned file with a wider mode is refused unchanged", func(t *testing.T) {
		f := newRoot(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o644)
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(ctx), reasonUnsafeMetadata)
		if statOf(t, f.target).Mode&0o7777 != 0o644 || f.cli.calls != 0 {
			t.Fatal("the refused file was changed or the CLI ran")
		}
	})
	t.Run("a policy that expects another owner refuses root-owned directories", func(t *testing.T) {
		f := newRoot(t, ModeImportKeyOnly)
		f.pol.UID, f.pol.GID = 1, 1
		_, err := f.open()
		wantCredentialError(t, err, reasonUnsafePath)
		if f.cli.calls != 0 {
			t.Fatal("the CLI ran for a refused session")
		}
	})
	t.Run("a file owned by another user is refused when the namespace can create one", func(t *testing.T) {
		f := newRoot(t, ModeImportKeyOnly)
		writeFile(t, f.target, []byte(importOriginal(credOldKey)), 0o600)
		if err := os.Chown(f.target, 1, 1); err != nil {
			t.Logf("this namespace cannot create a second owner; the foreign-owner file check is not exercised here")
			return
		}
		s := f.mustOpen()
		wantCredentialError(t, s.prepareCandidate(ctx), reasonUnsafeMetadata)
		if statOf(t, f.target).Uid != 1 || f.cli.calls != 0 {
			t.Fatal("the refused file's owner was changed or the CLI ran")
		}
	})
}
