package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/state"
)

// TestDeviceBackupRefusesSymlinkedSource: a client's backup looks at its
// folders just before it runs, as a server's does. A folder that has
// become a symbolic link fails the run with the reason: restic would
// save the link and none of the files behind it, and the run would count
// as a success with nothing of the folder in the snapshot.
func TestDeviceBackupRefusesSymlinkedSource(t *testing.T) {
	t.Parallel()
	needRestic(t)
	ctx := context.Background()
	w := newEchoWorld(t)
	box := w.newBox("Home", deviceBoxConfig)
	dev := w.newBox("laptop-a", deviceConfig)
	dv := enrolDevice(t, box, dev, "laptop-a")

	parent := t.TempDir()
	src := filepath.Join(parent, "Documents")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "notes.txt"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.api.UpdateDeviceSettings(ctx, localapi.DeviceSettingsRequest{Sources: &[]string{src}}); err != nil {
		t.Fatal(err)
	}
	if run := deviceBackup(t, dev, 0); run.Result != state.RunResultOK || run.Snapshot == "" {
		t.Fatalf("first run = %+v", run)
	}
	waitFor(t, 30*time.Second, "the server records the first run", func() bool {
		bs, err := box.api.Set(ctx, dv.SetID)
		return err == nil && bs.Run.Snapshots == 1
	})

	// The folder moves and a link takes its place (a disk was added, a
	// sync tool relocated it).
	moved := filepath.Join(parent, "Documents.moved")
	if err := os.Rename(src, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, src); err != nil {
		t.Fatal(err)
	}
	run := deviceBackup(t, dev, 1)
	if run.Result != state.RunResultFailed || run.Snapshot != "" ||
		!strings.Contains(run.Error, "is now a symbolic link") || !strings.Contains(run.Error, src) {
		t.Fatalf("run with a folder that became a link = %+v", run)
	}
	self, err := dev.api.DeviceSelf(ctx)
	if err != nil || !strings.Contains(self.Run.LastError, "is now a symbolic link") {
		t.Fatalf("the client's run state: %+v, %v", self.Run, err)
	}
	if bs, err := box.api.Set(ctx, dv.SetID); err != nil || bs.Run.Snapshots != 1 {
		t.Fatalf("the server's set after the refused run: %d snapshots, %v", bs.Run.Snapshots, err)
	}
}
