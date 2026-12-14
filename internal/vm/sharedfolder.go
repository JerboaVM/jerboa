package vm

import (
	"fmt"
	"os"
)

// validateSharedFolders checks a VM's live host folders against what its
// VMM takes: max of them, each still a directory.
func validateSharedFolders(shares []SharedFolder, maxShares int) error {
	if len(shares) == 0 {
		return nil
	}
	if maxShares == 0 {
		return fmt.Errorf("this daemon's Spark does not share host folders live: update Spark, or copy the folder into the VM with -v DIR:/path:copy")
	}
	if len(shares) > maxShares {
		return fmt.Errorf("a Spark VM shares at most %d host folders", maxShares)
	}
	for _, share := range shares {
		info, err := os.Stat(share.HostPath)
		if err != nil {
			return fmt.Errorf("shared folder %s: %w", share.HostPath, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("shared folder %s is not a directory", share.HostPath)
		}
	}
	return nil
}
