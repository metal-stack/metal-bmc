package leases

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/metal-stack/metal-lib/pkg/testcommon"
)

// sampleKeaLeaseContent describes the same leases as sampleLeaseContent,
// 1561642821 is 2019/06/27 13:40:21 UTC and 1561618206 is 2019/06/27 06:50:06 UTC.
var sampleKeaLeaseContent = `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561642821,1,0,0,,0,,0
192.168.2.30,ac:1f:6b:35:ab:2d,,600,1561618206,1,0,0,,0,,0
`

func Test_parseKeaLeasesFile(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    Leases
		wantErr error
	}{
		{
			name: "empty file",
		},
		{
			name: "header line only",
			data: "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id\n",
		},
		{
			name:    "missing mandatory column",
			data:    "address,client_id,valid_lifetime,expire\n192.168.2.27,,600,1561642821\n",
			wantErr: fmt.Errorf(`missing "hwaddr" column in header line: address,client_id,valid_lifetime,expire`),
		},
		{
			name: "invalid valid lifetime",
			data: `address,hwaddr,client_id,valid_lifetime,expire
192.168.2.27,ac:1f:6b:35:ac:62,,forever,1561642821
`,
			wantErr: fmt.Errorf("invalid valid_lifetime on line 2: %w", &strconv.NumError{Func: "ParseInt", Num: "forever", Err: strconv.ErrSyntax}),
		},
		{
			name: "invalid expire",
			data: `address,hwaddr,client_id,valid_lifetime,expire
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561642821
192.168.2.30,ac:1f:6b:35:ab:2d,,600,tomorrow
`,
			wantErr: fmt.Errorf("invalid expire on line 3: %w", &strconv.NumError{Func: "ParseInt", Num: "tomorrow", Err: strconv.ErrSyntax}),
		},
		{
			name: "the last entry of an address wins because the memfile is written append-only",
			data: `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561642821,1,0,0,,0,,0
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561643421,1,0,0,,0,,0
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ac:62",
					Ip:    "192.168.2.27",
					Begin: time.Date(2019, 06, 27, 13, 40, 21, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 13, 50, 21, 0, time.UTC),
				},
			},
		},
		{
			name: "skip when the lease was removed with a valid lifetime of zero",
			data: `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561642821,1,0,0,,0,,0
192.168.2.30,ac:1f:6b:35:ab:2d,,600,1561618206,1,0,0,,0,,0
192.168.2.27,ac:1f:6b:35:ac:62,,0,1561642821,1,0,0,,0,,0
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			},
		},
		{
			name: "skip when the lease is declined, expired-reclaimed or released",
			data: `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.27,ac:1f:6b:35:ac:62,,600,1561642821,1,0,0,,1,,0
192.168.2.28,ac:1f:6b:35:ac:63,,600,1561642821,1,0,0,,2,,0
192.168.2.29,ac:1f:6b:35:ac:64,,600,1561642821,1,0,0,,4,,0
192.168.2.30,ac:1f:6b:35:ab:2d,,600,1561618206,1,0,0,,0,,0
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			},
		},
		{
			name: "skip when mac address is missing",
			data: `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.27,,,600,1561642821,1,0,0,,0,,0
192.168.2.30,ac:1f:6b:35:ab:2d,,600,1561618206,1,0,0,,0,,0
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			},
		},
		{
			name: "columns are looked up by name, so older kea versions and a different order work as well",
			data: `expire,valid_lifetime,hwaddr,address,client_id,subnet_id,fqdn_fwd,fqdn_rev,hostname
1561618206,600,ac:1f:6b:35:ab:2d,192.168.2.30,,1,0,0,
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			},
		},
		{
			name: "kea escapes commas and does not quote fields, quotes are part of the value",
			data: `address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id
192.168.2.30,ac:1f:6b:35:ab:2d,,600,1561618206,1,0,0,"host&#x2cwith&#x2ccomma,0,{ "ISC": { "relay-agent-info": { "relay-id": "AA"&#x2c "sub-options": "0x0104AABBCCDD" } } },0
`,
			want: Leases{
				{
					Mac:   "ac:1f:6b:35:ab:2d",
					Ip:    "192.168.2.30",
					Begin: time.Date(2019, 06, 27, 6, 40, 06, 0, time.UTC),
					End:   time.Date(2019, 06, 27, 6, 50, 06, 0, time.UTC),
				},
			},
		},
		{
			name: "real example",
			data: sampleKeaLeaseContent,
			want: Leases{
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
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotErr := parseKeaLeasesFile(slog.Default(), tt.data)
			if diff := cmp.Diff(tt.wantErr, gotErr, testcommon.ErrorStringComparer()); diff != "" {
				t.Errorf("error diff = %s", diff)
				return
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("diff = %s", diff)
			}
		})
	}
}

// Test_bothFormatsYieldTheSameLeases makes sure that it does not matter
// for the rest of the application which dhcp server the leases were read from.
func Test_bothFormatsYieldTheSameLeases(t *testing.T) {
	isc, err := parseIscLeasesFile(slog.Default(), sampleLeaseContent)
	if err != nil {
		t.Fatalf("unable to parse isc leases: %s", err)
	}

	kea, err := parseKeaLeasesFile(slog.Default(), sampleKeaLeaseContent)
	if err != nil {
		t.Fatalf("unable to parse kea leases: %s", err)
	}

	if diff := cmp.Diff(isc, kea); diff != "" {
		t.Errorf("diff = %s", diff)
	}
}

func Test_readKeaLeases(t *testing.T) {
	const header = "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id\n"

	entry := func(ip string, lifetime, expire int64) string {
		return fmt.Sprintf("%s,ac:1f:6b:35:ac:62,,%d,%d,1,0,0,,0,,0\n", ip, lifetime, expire)
	}
	lease := func(ip string, expire int64) Lease {
		return Lease{
			Mac:   "ac:1f:6b:35:ac:62",
			Ip:    ip,
			Begin: time.Unix(expire-600, 0).UTC(),
			End:   time.Unix(expire, 0).UTC(),
		}
	}

	tests := []struct {
		name string
		// file contents by suffix
		files map[string]string
		want  Leases
	}{
		{
			name:  "no cleanup so far",
			files: map[string]string{"": header + entry("10.0.0.1", 600, 1000)},
			want:  Leases{lease("10.0.0.1", 1000)},
		},
		{
			name: "after a cleanup the leases are only in the previous file",
			files: map[string]string{
				"":   header,
				".2": header + entry("10.0.0.1", 600, 1000),
			},
			want: Leases{lease("10.0.0.1", 1000)},
		},
		{
			name: "later files win during a cleanup",
			files: map[string]string{
				".2": header + entry("10.0.0.1", 600, 1000) + entry("10.0.0.2", 600, 1000) + entry("10.0.0.3", 600, 1000),
				".1": header + entry("10.0.0.2", 600, 2000) + entry("10.0.0.3", 600, 2000),
				"":   header + entry("10.0.0.3", 600, 3000),
			},
			want: Leases{lease("10.0.0.1", 1000), lease("10.0.0.2", 2000), lease("10.0.0.3", 3000)},
		},
		{
			name: "a lease can be removed in a later file",
			files: map[string]string{
				".2": header + entry("10.0.0.1", 600, 1000) + entry("10.0.0.2", 600, 1000),
				"":   header + entry("10.0.0.1", 0, 1000),
			},
			want: Leases{lease("10.0.0.2", 1000)},
		},
		{
			name: "the finish file replaces the previous and the input file",
			files: map[string]string{
				".completed": header + entry("10.0.0.1", 600, 2000),
				".2":         header + entry("10.0.0.2", 600, 1000),
				".1":         header + entry("10.0.0.3", 600, 1000),
				"":           header + entry("10.0.0.4", 600, 3000),
			},
			want: Leases{lease("10.0.0.1", 2000), lease("10.0.0.4", 3000)},
		},
		{
			name: "the unfinished output of a cleanup is ignored",
			files: map[string]string{
				".output": header + "10.0.0.1,ac:1f",
				"":        header + entry("10.0.0.2", 600, 1000),
			},
			want: Leases{lease("10.0.0.2", 1000)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaseFile := filepath.Join(t.TempDir(), "kea-leases4.csv")
			for suffix, data := range tt.files {
				if err := os.WriteFile(leaseFile+suffix, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}

			got, err := ReadLeases(slog.Default(), leaseFile)
			if err != nil {
				t.Fatalf("unable to read leases: %s", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("diff = %s", diff)
			}
		})
	}
}

// Test_readKeaLeases_duringCleanup reads the leases while the files are continuously moved
// in the same way as kea does it, no read may miss the latest renewal of the lease.
func Test_readKeaLeases_duringCleanup(t *testing.T) {
	const header = "address,hwaddr,client_id,valid_lifetime,expire\n"

	leaseFile := filepath.Join(t.TempDir(), "kea-leases4.csv")
	entry := func(expire int64) string {
		return fmt.Sprintf("10.0.0.1,ac:1f:6b:35:ac:62,,600,%d\n", expire)
	}

	const start = 1561642821
	// the end of the lease that was written most recently
	var renewed atomic.Int64
	renewed.Store(start)
	if err := os.WriteFile(leaseFile, []byte(header+entry(start)), 0600); err != nil {
		t.Fatal(err)
	}

	cleanup := func() error {
		expire := renewed.Load() + 1
		content := []byte(header + entry(expire))
		f, err := os.OpenFile(leaseFile, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(entry(expire))
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		renewed.Store(expire)

		if err := os.Rename(leaseFile, leaseFile+".1"); err != nil {
			return err
		}
		if err := os.WriteFile(leaseFile, []byte(header), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(leaseFile+".output", content, 0600); err != nil {
			return err
		}
		if err := os.Rename(leaseFile+".output", leaseFile+".completed"); err != nil {
			return err
		}
		for _, suffix := range []string{".2", ".1"} {
			if err := os.Remove(leaseFile + suffix); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return os.Rename(leaseFile+".completed", leaseFile+".2")
	}

	done := make(chan error, 1)
	go func() {
		for range 300 {
			if err := cleanup(); err != nil {
				done <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		done <- nil
	}()

	var (
		failure    string
		consistent int
	)
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("unable to simulate the cleanup: %s", err)
			}
			running = false
		default:
		}

		// keep on looping after a failure until the simulation has finished with the directory
		//
		// a single attempt is used here, because the files are moved so often that all attempts
		// of readKeaLeases can be interrupted, which is a matter of the speed of the machine
		expected := renewed.Load()
		got, ok, err := tryReadKeaLeases(slog.Default(), leaseFile)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && !ok:
			// noticed that the files were moved
			continue
		case err != nil:
			failure = fmt.Sprintf("unable to read leases: %s", err)
		case len(got) != 1:
			failure = fmt.Sprintf("expected exactly one lease, got: %v", got)
		case got[0].End.Unix() < expected:
			failure = fmt.Sprintf("got an outdated lease, expected end %d, got %d", expected, got[0].End.Unix())
		}
		consistent++
	}

	if failure != "" {
		t.Fatal(failure)
	}
	// the last read happens after the simulation has finished and thus always succeeds
	if consistent == 0 {
		t.Fatal("expected at least one consistent read")
	}
}
