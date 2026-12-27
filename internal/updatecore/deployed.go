package updatecore

// Deployed marker (PLAN.md §3.17): a hidden file at the boot-partition
// root that records the verified image checksum whose kernel + managed payload
// were written completely. The controller uses it to distinguish "the
// kernel file exists" from "the release was fully staged"; stagePartition
// writes it last and removes it before rewriting payload files.

import (
	"os"
	"path/filepath"
	"strings"
)

const deployedMarkerName = ".simplek8s.deployed"

func deployedMarkerPath(partRoot string) string {
	return filepath.Join(partRoot, deployedMarkerName)
}

// readDeployedChecksum returns the checksum recorded in the deployed
// marker, or "" when the marker is absent or malformed (not synced).
func readDeployedChecksum(partRoot string) (string, error) {
	b, err := os.ReadFile(deployedMarkerPath(partRoot))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	fields := strings.Fields(string(b))
	if len(fields) != 3 {
		return "", nil
	}
	return fields[2], nil
}

// writeDeployedMarker records the fully staged release.
func writeDeployedMarker(partRoot string, req StageRequest) error {
	line := req.Version + " " + req.Arch + " " + req.Checksum + "\n"
	return os.WriteFile(deployedMarkerPath(partRoot), []byte(line), 0o644)
}
