package leases

import (
	"fmt"
	"log/slog"
	"os"
	"time"
)

func (l Leases) FilterActive() Leases {
	active := Leases{}
	now := time.Now()
	for _, lease := range l {
		if lease.End.Before(now) {
			continue
		}
		active = append(active, lease)
	}
	return active
}

func (l Leases) LatestByMac() map[string]Lease {
	byMac := map[string]Lease{}
	for _, lease := range l {
		if e, ok := byMac[lease.Mac]; !ok {
			byMac[lease.Mac] = lease
		} else if lease.End.After(e.End) {
			byMac[lease.Mac] = lease
		}
	}
	return byMac
}

// ReadLeases reads the lease file at the given path and parses it in the given format.
// For the kea format this includes the files that the lease file cleanup leaves next to it.
func ReadLeases(log *slog.Logger, leaseFilePath string, format Format) (Leases, error) {
	if format == FormatKea {
		leases, err := readKeaLeases(log, leaseFilePath)
		if err != nil {
			return nil, fmt.Errorf("unable to read kea lease files: %w", err)
		}
		return leases, nil
	}

	data, err := os.ReadFile(leaseFilePath)
	if err != nil {
		return nil, err
	}

	leases, err := parseLeasesFile(log, string(data), format)
	if err != nil {
		return nil, fmt.Errorf("unable to parse lease file: %w", err)
	}

	return leases, nil
}
