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

// ReadLeases reads the lease file at the given path, the format of the file is detected.
// For the kea format this includes the files that the lease file cleanup leaves next to it.
func ReadLeases(log *slog.Logger, leaseFilePath string) (Leases, error) {
	format, err := detectFormat(leaseFilePath)
	if err != nil {
		return nil, fmt.Errorf("unable to detect format of lease file: %w", err)
	}

	log.Info("reading leases", "file", leaseFilePath, "format", format)

	switch format {
	case FormatKea:
		leases, err := readKeaLeases(log, leaseFilePath)
		if err != nil {
			return nil, fmt.Errorf("unable to read kea lease files: %w", err)
		}
		return leases, nil
	case FormatIsc:
		data, err := os.ReadFile(leaseFilePath)
		if err != nil {
			return nil, err
		}

		leases, err := parseIscLeasesFile(log, string(data))
		if err != nil {
			return nil, fmt.Errorf("unable to parse lease file: %w", err)
		}
		return leases, nil
	default:
		log.Warn("lease file is empty", "file", leaseFilePath)
		return nil, nil
	}
}
