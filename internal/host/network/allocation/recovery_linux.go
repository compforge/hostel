//go:build linux

package allocation

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Open validates ownership before calling cleanup for each record in this
// carrier and boot. A failed cleanup retains its record and blocks admission.
// A nonblocking process-lifetime lock prevents takeover of a live instance.
func Open(ctx context.Context, directory string, cleanup func(context.Context, Record) error) (*Store, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(directory, "owner.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("network state directory already owned: %w", err)
	}
	s := &Store{directory: directory, lock: lock}
	fail := func(err error) (*Store, error) { _ = s.Close(); return nil, err }
	s.carrier, err = os.Readlink("/proc/self/ns/net")
	if err != nil {
		return fail(err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return fail(err)
	}
	s.boot = strings.TrimSpace(string(boot))
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fail(err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			return fail(err)
		}
		var record Record
		if err := json.Unmarshal(raw, &record); err != nil {
			return fail(err)
		}
		if err := record.validate(); err != nil {
			return fail(err)
		}
		if entry.Name() != record.Name+".json" {
			return fail(fmt.Errorf("allocation filename does not match identity: %s", entry.Name()))
		}
		if record.Carrier == s.carrier && record.Boot == s.boot {
			cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = cleanup(cleanupCtx, record)
			cancel()
			if err != nil {
				return fail(fmt.Errorf("recover network owner=%s allocation=%s: %w", record.Key, record.Name, err))
			}
			log.Printf("network: recovered allocation owner=%s kind=%s allocation=%s uid=%d", record.Key, record.Kind, record.Name, record.UID)
		} else {
			log.Printf("network: discarded allocation record owner=%s allocation=%s reason=carrier_changed", record.Key, record.Name)
		}
		if err := s.Remove(&record); err != nil {
			return fail(err)
		}
	}
	return s, nil
}
