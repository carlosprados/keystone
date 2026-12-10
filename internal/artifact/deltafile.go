package artifact

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/gabstv/go-bsdiff/pkg/bsdiff"
	"github.com/klauspost/compress/zstd"
)

// ErrDeltaBaseMismatch means the file on the device is not the one the patch
// was made from: the device skipped a publication, or the file was changed in
// place. The full download covers it.
var ErrDeltaBaseMismatch = errors.New("local base is not the version the patch starts from")

// FileDelta describes a patch that rebuilds one file, as a signed dataset
// manifest declares it.
type FileDelta struct {
	// URI is the patch itself; Server is a delta server asked for
	// <server>/delta/<BaseSHA256>/<SHA256>. Exactly one is set.
	URI, Server string
	BaseSHA256  string
	SHA256      string
	Format      string
}

// RebuildFileViaDelta writes to dst the file d describes, rebuilt from base and
// a downloaded patch, and verified against d.SHA256 before it is written.
//
// Every failure is ordinary — a base from another version, a patch that is
// missing or does not apply — and the caller downloads the whole payload
// instead. Nothing is left at dst unless the result verified.
func RebuildFileViaDelta(ctx context.Context, base, dst string, d FileDelta, cfg DownloadConfig) error {
	if d.Format != "" && d.Format != DeltaFormatBsdiffZstd {
		return fmt.Errorf("%w: %q", ErrUnsupportedDeltaFormat, d.Format)
	}
	fi, err := os.Stat(base)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNoDeltaBase, err)
	}
	if limit := maxDeltaBaseBytes(); limit > 0 && fi.Size() > limit {
		return fmt.Errorf("base is %d bytes, over the %d-byte delta limit (KEYSTONE_DELTA_MAX_BASE_BYTES)", fi.Size(), limit)
	}
	baseBytes, release, err := mapFile(base)
	if err != nil {
		return err
	}
	defer release()
	if got := SHA256Bytes(baseBytes); got != d.BaseSHA256 {
		return fmt.Errorf("%w: %s is %s, the patch starts from %s", ErrDeltaBaseMismatch, filepath.Base(base), got[:12], short(d.BaseSHA256))
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(dst), ".delta-")
	if err != nil {
		return fmt.Errorf("create delta temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var res *DownloadResult
	if d.URI != "" {
		// A patch named in the manifest is there or it is not: the retry on
		// 404 exists for delta servers that generate on demand.
		res, err = DownloadWithResume(ctx, tmpDir, d.URI, cfg)
	} else {
		var url string
		if url, err = DeltaURL(d.Server, d.BaseSHA256, d.SHA256); err == nil {
			res, err = fetchPatch(ctx, tmpDir, url, cfg)
		}
	}
	if err != nil {
		return fmt.Errorf("download patch: %w", err)
	}
	pf, err := os.Open(res.Path)
	if err != nil {
		return fmt.Errorf("open patch: %w", err)
	}
	raw, err := decodeZstd(pf)
	_ = pf.Close()
	if err != nil {
		return fmt.Errorf("decompress patch: %w", err)
	}
	out, err := applyRawPatch(baseBytes, raw, d.SHA256)
	if err != nil {
		return err
	}

	tmp := filepath.Join(tmpDir, "rebuilt")
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return fmt.Errorf("write rebuilt file: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("place rebuilt file: %w", err)
	}
	log.Printf("[artifact] delta applied: %s (%d B) + %d B patch -> %s (%d B)",
		filepath.Base(base), len(baseBytes), res.Size, filepath.Base(dst), len(out))
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// GenerateDelta makes the patch that turns base into target, in the format
// the agent applies (DeltaFormatBsdiffZstd), and checks that it does before
// returning it. For publishers; an agent never generates.
//
// bsdiff's suffix sort needs memory several times the size of base: this is
// meant for a publishing host, not a device.
func GenerateDelta(base, target []byte) ([]byte, error) {
	raw, err := bsdiff.Bytes(base, target)
	if err != nil {
		return nil, fmt.Errorf("bsdiff: %w", err)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return nil, err
	}
	patch := enc.EncodeAll(raw, nil)
	_ = enc.Close()
	if _, err := ApplyDelta(DeltaFormatBsdiffZstd, base, patch, SHA256Bytes(target)); err != nil {
		return nil, fmt.Errorf("the generated patch does not rebuild the target: %w", err)
	}
	return patch, nil
}
