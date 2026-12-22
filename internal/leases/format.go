package leases

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Format describes the lease file format of the dhcp server in use.
type Format string

const (
	// FormatIsc is the lease file format written by the isc-dhcp-server, usually /var/lib/dhcp/dhcpd.leases.
	FormatIsc Format = "isc"
	// FormatKea is the memfile lease file format written by the kea-dhcp-server, usually /var/lib/kea/kea-leases4.csv.
	FormatKea Format = "kea"

	// formatUnknown is the format of an empty lease file, it does not contain any leases.
	formatUnknown Format = ""
)

// iscStatements are the statements that can start an entry in the lease file of the isc-dhcp-server.
var iscStatements = []string{
	"authoring-byte-order", "class", "failover", "group", "host", "lease", "server-duid", "subclass",
}

// detectFormat detects the format of the lease file at the given path by its first line.
func detectFormat(leaseFilePath string) (Format, error) {
	line, err := firstLine(leaseFilePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return formatUnknown, err
	}

	if line == "" {
		// the lease file of kea is missing or empty for a short moment while it is rotated. The files
		// are checked in the order in which the leases are moved, so none of the moves is missed.
		for _, suffix := range []string{keaSuffixInput, keaSuffixFinish, keaSuffixPrevious} {
			if _, statErr := os.Stat(leaseFilePath + suffix); statErr == nil {
				return FormatKea, nil
			}
		}
		return formatUnknown, err
	}

	if strings.HasPrefix(line, keaColumnAddress+",") {
		return FormatKea, nil
	}
	if strings.HasPrefix(line, "#") || slices.Contains(iscStatements, strings.Fields(line)[0]) {
		return FormatIsc, nil
	}

	return formatUnknown, fmt.Errorf("%s is neither a lease file of the isc-dhcp-server nor of the kea-dhcp-server, it starts with: %.100q", leaseFilePath, line)
}

// firstLine returns the first line that is not blank or an empty string if there is none.
func firstLine(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
	}()

	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if line = strings.TrimSpace(line); line != "" || err != nil {
			return line, nil
		}
	}
}
