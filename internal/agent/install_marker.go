package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// installMarkerFile records that a working directory's install script ran,
// and which script it was.
const installMarkerFile = ".installed"

// markerScriptPrefix starts the marker's first line, followed by the sha256 of
// the install script that ran.
const markerScriptPrefix = "script-sha256 "

func scriptDigest(script string) string {
	sum := sha256.Sum256([]byte(script))
	return hex.EncodeToString(sum[:])
}

// installNeeded says whether script has to run in workDir: no marker, or a
// marker naming another script. The version name does not identify the
// recipe: the same name+version republished with a corrected install script
// used to find the marker and skip it, leaving the component unconfigured.
//
// A marker from an agent before v0.26.0 names no script and counts as
// installed: running every component's install again on the first apply after
// an upgrade would be a surprise across the whole fleet.
func installNeeded(workDir, script string) bool {
	data, err := os.ReadFile(filepath.Join(workDir, installMarkerFile))
	if err != nil {
		return true
	}
	first, _, _ := strings.Cut(string(data), "\n")
	recorded, ok := strings.CutPrefix(first, markerScriptPrefix)
	if !ok {
		return false
	}
	if recorded != scriptDigest(script) {
		log.Printf("[agent] install script for %s changed since it last ran; running it again", workDir)
		return true
	}
	return false
}

// markInstalled records that script ran in workDir.
func markInstalled(workDir, script string) {
	content := markerScriptPrefix + scriptDigest(script) + "\n" + time.Now().Format(time.RFC3339) + "\n"
	if err := os.WriteFile(filepath.Join(workDir, installMarkerFile), []byte(content), 0o644); err != nil {
		log.Printf("[agent] WARNING could not record that %s was installed; the install script runs again next time: %v", workDir, err)
	}
}
