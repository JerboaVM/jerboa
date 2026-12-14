package volume

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/AitorConS/jerboa/internal/durable"
)

// initFile, beside a volume's disk, records that the daemon initialized the
// database whose data the volume holds (POSTGRES_PASSWORD and the like), so
// it is never done again. Anything that replaces the disk's content removes
// it first.
const initFile = "jerboa-init.json"

// InitRecord is what initFile holds.
type InitRecord struct {
	// Engine is the database engine, "postgres" or "mysql".
	Engine string `json:"engine"`
	// Applied is false when the data had been initialized before and the
	// daemon changed nothing.
	Applied bool      `json:"applied"`
	At      time.Time `json:"at"`
}

func initPath(disk string) string { return filepath.Join(filepath.Dir(disk), initFile) }

// ReadInit returns the record of the volume whose disk is disk; ok is false
// when it has none.
func ReadInit(disk string) (rec InitRecord, ok bool, err error) {
	data, err := os.ReadFile(initPath(disk)) //nolint:gosec // G304: beside a volume disk of the store.
	if errors.Is(err, os.ErrNotExist) {
		return InitRecord{}, false, nil
	}
	if err != nil {
		return InitRecord{}, false, fmt.Errorf("read the initialization record of %s: %w", disk, err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return InitRecord{}, false, fmt.Errorf("read the initialization record of %s: %w", disk, err)
	}
	return rec, true, nil
}

// WriteInit records that the volume whose disk is disk was initialized.
func WriteInit(disk string, rec InitRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode the initialization record: %w", err)
	}
	if err := durable.WriteFile(initPath(disk), data, 0o600); err != nil {
		return fmt.Errorf("record the initialization of %s: %w", disk, err)
	}
	return nil
}

// clearInit removes the record before the disk's content is replaced: a
// crash between the two leaves no record, so the next run looks at the
// data again instead of trusting a record of other data.
func clearInit(disk string) error {
	if err := os.Remove(initPath(disk)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the initialization record of %s: %w", disk, err)
	}
	durable.SyncDir(filepath.Dir(disk))
	return nil
}
