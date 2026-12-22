package leases

import (
	"log/slog"
	"os"
	"path"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterActive(t *testing.T) {
	l, err := parseIscLeasesFile(slog.Default(), sampleLeaseContent)
	require.NoError(t, err)
	assert.Equal(t, Leases{}, l.FilterActive())
}

func TestLatestByMac(t *testing.T) {
	l1 := Lease{
		Mac: "aa:aa",
		End: time.Now(),
	}
	l2 := Lease{
		Mac: "bb:bb",
		End: time.Now(),
	}
	l3 := Lease{
		Mac: "aa:aa",
		End: time.Now().AddDate(0, 0, -1),
	}
	leases := Leases{l1, l2, l3}
	byMac := leases.LatestByMac()
	expected := map[string]Lease{"aa:aa": l1, "bb:bb": l2}
	assert.Equal(t, expected, byMac)
}

func TestReadLeases(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name: "isc",
			data: sampleLeaseContent,
		},
		{
			name: "kea",
			data: sampleKeaLeaseContent,
		},
		{
			name:    "unsupported format",
			data:    "foo\n",
			wantErr: "unable to detect format of lease file: ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaseFile := path.Join(t.TempDir(), "leases")
			require.NoError(t, os.WriteFile(leaseFile, []byte(tt.data), 0600))

			l, err := ReadLeases(slog.Default(), leaseFile)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			expected := Leases{
				{
					Mac:   "ac:1f:6b:35:ac:62",
					Ip:    "192.168.2.27",
					Begin: time.Date(2019, 06, 27, 13, 30, 21, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 13, 40, 21, 0, time.UTC),
				},
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			}
			assert.Equal(t, expected, l)
		})
	}
}

func TestReadLeasesOfNonExistingFile(t *testing.T) {
	_, err := ReadLeases(slog.Default(), path.Join(t.TempDir(), "does-not-exist"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestReadLeasesOfEmptyFile(t *testing.T) {
	leaseFile := path.Join(t.TempDir(), "leases")
	require.NoError(t, os.WriteFile(leaseFile, nil, 0600))

	l, err := ReadLeases(slog.Default(), leaseFile)
	require.NoError(t, err)
	assert.Empty(t, l)
}
