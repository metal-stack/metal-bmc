package leases

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	keaColumnAddress       = "address"
	keaColumnHwAddr        = "hwaddr"
	keaColumnValidLifetime = "valid_lifetime"
	keaColumnExpire        = "expire"
	keaColumnState         = "state"

	// keaStateDefault is the state of a lease that is actually assigned to a client,
	// every other state (declined, expired-reclaimed, released) describes a lease
	// that is not in use.
	keaStateDefault = "0"
)

// The kea-dhcp-server regularly cleans up its lease file (lfc-interval, every hour by default).
// It moves the current lease file to the input file, continues with a new and empty lease file
// and lets the kea-lfc process merge the previous and the input file into the finish file, which
// then becomes the new previous file. The leases are therefore spread over all of these files.
const (
	keaSuffixInput    = ".1"
	keaSuffixPrevious = ".2"
	keaSuffixFinish   = ".completed"

	keaReadAttempts   = 5
	keaReadRetryDelay = 100 * time.Millisecond
)

// readKeaLeases reads the lease file at the given path together with the files that the lease
// file cleanup of the kea-dhcp-server leaves next to it.
func readKeaLeases(log *slog.Logger, leaseFilePath string) (Leases, error) {
	for attempt := 1; ; attempt++ {
		leases, consistent, err := tryReadKeaLeases(log, leaseFilePath)
		if err == nil && consistent {
			return leases, nil
		}
		// the lease file does not exist for a short moment while it is rotated
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if attempt == keaReadAttempts {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("lease files kept changing while reading them: %s", leaseFilePath)
		}

		log.Debug("lease file cleanup interfered with reading the lease files, retrying", "attempt", attempt)
		time.Sleep(keaReadRetryDelay)
	}
}

// tryReadKeaLeases returns false if the lease files were moved while reading them, in
// which case leases can be missing.
func tryReadKeaLeases(log *slog.Logger, leaseFilePath string) (Leases, bool, error) {
	before, err := statKeaLeaseFiles(leaseFilePath)
	if err != nil {
		return nil, false, err
	}

	// this is the order in which kea itself loads the files, later entries win
	suffixes := []string{keaSuffixPrevious, keaSuffixInput, ""}
	if before[keaSuffixFinish] != nil {
		// already contains the leases of the previous and the input file
		suffixes = []string{keaSuffixFinish, ""}
	}

	leases := newKeaLeases()
	for _, suffix := range suffixes {
		if suffix != "" && before[suffix] == nil {
			continue
		}

		data, err := os.ReadFile(leaseFilePath + suffix)
		if err != nil {
			return nil, false, err
		}

		if err := leases.add(log, string(data)); err != nil {
			return nil, false, fmt.Errorf("%s: %w", leaseFilePath+suffix, err)
		}
	}

	after, err := statKeaLeaseFiles(leaseFilePath)
	if err != nil {
		return nil, false, err
	}

	for suffix := range before {
		if before[suffix] == nil && after[suffix] == nil {
			continue
		}
		if before[suffix] == nil || after[suffix] == nil || !os.SameFile(before[suffix], after[suffix]) {
			return nil, false, nil
		}
	}

	return leases.list(), true, nil
}

// statKeaLeaseFiles returns the file infos by suffix, which are nil for files that do not
// exist. Only the lease file itself has to exist.
func statKeaLeaseFiles(leaseFilePath string) (map[string]os.FileInfo, error) {
	infos := map[string]os.FileInfo{}
	for _, suffix := range []string{"", keaSuffixInput, keaSuffixPrevious, keaSuffixFinish} {
		info, err := os.Stat(leaseFilePath + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				infos[suffix] = nil
				continue
			}
			return nil, err
		}
		infos[suffix] = info
	}
	return infos, nil
}

// parseKeaLeasesFile parses the content of a single memfile lease file of the kea-dhcp-server.
func parseKeaLeasesFile(log *slog.Logger, data string) (Leases, error) {
	leases := newKeaLeases()
	if err := leases.add(log, data); err != nil {
		return nil, err
	}
	return leases.list(), nil
}

// keaLeases collects the leases of one or more memfile lease files.
type keaLeases struct {
	// preserves the order in which the addresses appear in the lease files
	addresses []string
	seen      map[string]bool
	byAddress map[string]Lease
}

func newKeaLeases() *keaLeases {
	return &keaLeases{
		seen:      map[string]bool{},
		byAddress: map[string]Lease{},
	}
}

func (k *keaLeases) list() Leases {
	var leases Leases
	for _, address := range k.addresses {
		if lease, ok := k.byAddress[address]; ok {
			leases = append(leases, lease)
		}
	}
	return leases
}

// add parses the memfile lease file format of the kea-dhcp-server.
//
// The memfile is a csv file whose first line contains the column names. It is written
// append-only, so the same address can occur several times, whereby the last entry
// wins. A lease is removed by appending it with a valid lifetime of zero.
//
// Kea does not quote fields. It escapes separators and line breaks inside of a field as
// &#x<hex>, but writes quotes as they are, e.g. in the json of the user context. This is
// why encoding/csv cannot be used and splitting at the separator is sufficient.
func (k *keaLeases) add(log *slog.Logger, data string) error {
	var columns map[string]int

	for i, text := range strings.Split(data, "\n") {
		line := i + 1

		if strings.TrimSpace(text) == "" {
			continue
		}
		entry := strings.Split(text, ",")

		if columns == nil {
			columns = map[string]int{}
			for i, name := range entry {
				columns[strings.TrimSpace(name)] = i
			}
			for _, required := range []string{keaColumnAddress, keaColumnHwAddr, keaColumnValidLifetime, keaColumnExpire} {
				if _, ok := columns[required]; !ok {
					return fmt.Errorf("missing %q column in header line: %s", required, strings.TrimSpace(text))
				}
			}
			continue
		}

		// kea appended columns over the versions, so the number of fields can vary from entry to entry
		field := func(name string) string {
			i, ok := columns[name]
			if !ok || i >= len(entry) {
				return ""
			}
			return strings.TrimSpace(entry[i])
		}

		address := field(keaColumnAddress)
		if address == "" {
			log.Warn("incomplete lease entry (missing ip address), skipping entry", "line", line)
			continue
		}
		if !k.seen[address] {
			k.seen[address] = true
			k.addresses = append(k.addresses, address)
		}

		validLifetime, err := strconv.ParseInt(field(keaColumnValidLifetime), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid %s on line %d: %w", keaColumnValidLifetime, line, err)
		}

		expire, err := strconv.ParseInt(field(keaColumnExpire), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid %s on line %d: %w", keaColumnExpire, line, err)
		}

		// kea removes a lease by appending it with a valid lifetime of zero, the state
		// column is not present in very old kea versions and defaults to the assigned state then
		state := field(keaColumnState)
		if validLifetime == 0 || (state != "" && state != keaStateDefault) {
			log.Debug("lease entry is not assigned to a client, skipping entry", "line", line, "ip", address, "state", state)
			delete(k.byAddress, address)
			continue
		}

		mac := field(keaColumnHwAddr)
		if mac == "" {
			log.Warn("incomplete lease entry (missing mac address), skipping entry", "line", line)
			delete(k.byAddress, address)
			continue
		}

		end := time.Unix(expire, 0).UTC()
		k.byAddress[address] = Lease{
			Mac:   mac,
			Ip:    address,
			Begin: end.Add(-time.Duration(validLifetime) * time.Second),
			End:   end,
		}
	}

	return nil
}
