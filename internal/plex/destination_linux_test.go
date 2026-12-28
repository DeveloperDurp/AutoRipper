package plex

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDestinationRejectsPipeRoot(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := DestinationExists(pipe, "Movie/Movie.mkv")
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("accepted a FIFO as an output directory")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("destination check blocked on FIFO")
	}
}
