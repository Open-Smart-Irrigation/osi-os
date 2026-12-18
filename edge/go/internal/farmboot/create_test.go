//go:build linux

package farmboot

import (
	"bytes"
	"log"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFarmFreshPublishedSyncWarning(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	if created, err := publishedFresh(unix.EIO); !created || err != nil || !bytes.Contains(out.Bytes(), []byte("database published but directory sync failed")) {
		t.Fatalf("created=%t err=%v log=%q", created, err, out.String())
	}
}
