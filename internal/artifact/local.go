package artifact

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"time"
)

// copyLocal serves a file:// URI: it copies the file into destPath, the place
// a download would have written, so the cache, the index and the sha256 and
// signature checks that follow are the same as for HTTP. The file is copied,
// never linked: bytes verified once must not change because the medium they
// came from (a USB stick, a mounted share) did.
//
// Every failure is fatal. A missing file is not a flaky network: retrying it
// with backoff only delays the error.
func copyLocal(ctx context.Context, src, destPath, partialPath string) (*DownloadResult, error) {
	start := time.Now()
	in, err := os.Open(src)
	if err != nil {
		return nil, &fatalError{fmt.Errorf("open local artifact: %w", err)}
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return nil, &fatalError{fmt.Errorf("stat local artifact: %w", err)}
	}
	// A device node or a FIFO would never end; a directory is not an artifact.
	if !info.Mode().IsRegular() {
		return nil, &fatalError{fmt.Errorf("local artifact %s is not a regular file", src)}
	}

	out, err := os.OpenFile(partialPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, &fatalError{fmt.Errorf("create %s: %w", partialPath, err)}
	}
	n, err := io.Copy(out, &ctxReader{ctx: ctx, r: in})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(partialPath)
		return nil, &fatalError{fmt.Errorf("copy local artifact %s: %w", src, err)}
	}
	if err := os.Rename(partialPath, destPath); err != nil {
		_ = os.Remove(partialPath)
		return nil, &fatalError{fmt.Errorf("finalize %s: %w", destPath, err)}
	}
	log.Printf("[artifact] copied %s from the device (%s)", src, formatBytes(n))
	return &DownloadResult{Path: destPath, Size: n, Duration: time.Since(start), Attempts: 1}, nil
}

// ctxReader stops a long copy (a large file on slow media) when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
