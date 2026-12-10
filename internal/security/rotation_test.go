package security

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// TestABundleWithTwoRootsVerifiesBoth is what a rotation rests on: while the
// bundle carries the old CA and the new one, what either signed verifies, so
// artifacts can move to the new key while a rollback still finds the old.
// Once the old CA is dropped, what only it signed is refused.
func TestABundleWithTwoRootsVerifiesBoth(t *testing.T) {
	oldCA := mint(t, "old-ca", nil, true, nil)
	newCA := mint(t, "new-ca", nil, true, nil)
	bundle := func(cas ...*issuer) string {
		var b []byte
		for _, ca := range cas {
			b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})...)
		}
		p := filepath.Join(t.TempDir(), "bundle.pem")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fOld, sOld, cOld := signed(t, mint(t, "old-signer", oldCA, false, codeSigning))
	fNew, sNew, cNew := signed(t, mint(t, "new-signer", newCA, false, codeSigning))

	both, err := LoadTrustBundle(bundle(oldCA, newCA))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDetached(fOld, sOld, cOld, both); err != nil {
		t.Errorf("during the rotation, the old CA's signature was refused: %v", err)
	}
	if err := VerifyDetached(fNew, sNew, cNew, both); err != nil {
		t.Errorf("during the rotation, the new CA's signature was refused: %v", err)
	}

	after, err := LoadTrustBundle(bundle(newCA))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDetached(fOld, sOld, cOld, after); err == nil {
		t.Error("after the old CA was dropped, what it signed still verified")
	}
	if err := VerifyDetached(fNew, sNew, cNew, after); err != nil {
		t.Errorf("after the rotation, the new CA's signature was refused: %v", err)
	}
}
