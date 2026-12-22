package leases

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_detectFormat(t *testing.T) {
	tests := []struct {
		name string
		// file contents by suffix
		files   map[string]string
		want    Format
		wantErr string
	}{
		{name: "isc", files: map[string]string{"": sampleLeaseContent}, want: FormatIsc},
		{name: "isc comment", files: map[string]string{"": "# The format of this file is documented in the dhcpd.leases(5) manual page.\n"}, want: FormatIsc},
		{name: "isc without comment", files: map[string]string{"": "\n\nauthoring-byte-order little-endian;\n"}, want: FormatIsc},
		{name: "isc with a single line", files: map[string]string{"": `server-duid "\000\001";`}, want: FormatIsc},
		{name: "kea", files: map[string]string{"": sampleKeaLeaseContent}, want: FormatKea},
		{name: "kea without leases", files: map[string]string{"": "address,hwaddr,client_id,valid_lifetime,expire\n"}, want: FormatKea},
		{name: "kea with an empty file during a cleanup", files: map[string]string{"": "", ".2": sampleKeaLeaseContent}, want: FormatKea},
		{name: "kea with a missing file during a cleanup", files: map[string]string{".1": sampleKeaLeaseContent}, want: FormatKea},
		{name: "empty", files: map[string]string{"": "\n"}, want: formatUnknown},
		{name: "backup of isc does not matter", files: map[string]string{"": "", "~": sampleLeaseContent}, want: formatUnknown},
		{name: "dnsmasq", files: map[string]string{"": "1797926400 aa:bb:cc:dd:ee:ff 10.0.0.1 host *\n"}, wantErr: `it starts with: "1797926400 aa:bb:cc:dd:ee:ff 10.0.0.1 host *"`},
		{name: "statement prefix", files: map[string]string{"": "leases\n"}, wantErr: `it starts with: "leases"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaseFile := filepath.Join(t.TempDir(), "leases")
			for suffix, data := range tt.files {
				require.NoError(t, os.WriteFile(leaseFile+suffix, []byte(data), 0600))
			}

			got, err := detectFormat(leaseFile)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, leaseFile+" is neither")
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_detectFormat_missingFile(t *testing.T) {
	_, err := detectFormat(filepath.Join(t.TempDir(), "leases"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
