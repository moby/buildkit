package uploadprovider

import (
	"io"
	"strings"
	"sync"
	"testing"
)

func TestUploaderAddConcurrent(t *testing.T) {
	u := New()
	const workers = 8
	const perWorker = 100

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				u.Add(io.NopCloser(strings.NewReader("x")))
			}
		}()
	}
	wg.Wait()

	u.mu.Lock()
	defer u.mu.Unlock()
	if got, want := len(u.m), workers*perWorker; got != want {
		t.Fatalf("got %d uploads, want %d", got, want)
	}
}
