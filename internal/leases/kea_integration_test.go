//go:build integration

package leases

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// the same version as used in the mini-lab
	keaImage    = "docker.cloudsmith.io/isc/docker/kea-dhcp4:3.0.5"
	clientImage = "busybox:1.37"

	keaConfigTemplate = `{
  "Dhcp4": {
    "interfaces-config": { "interfaces": [ "eth0" ] },
    "lease-database": {
      "type": "memfile",
      "persist": true,
      "name": "/var/lib/kea/kea-leases4.csv",
      "lfc-interval": 5
    },
    "valid-lifetime": 172800,
    "store-extended-info": true,
    "subnet4": [ { "id": 1, "subnet": "%s", "pools": [ { "pool": "%s - %s" } ] } ],
    "loggers": [ { "name": "kea-dhcp4", "severity": "INFO", "output_options": [ { "output": "stdout" } ] } ]
  }
}`
)

// TestIntegration_ReadLeases_kea leases addresses from a running kea-dhcp-server and makes sure
// that they can be read at any time, especially during and after the lease file cleanup of kea.
func TestIntegration_ReadLeases_kea(t *testing.T) {
	var (
		name      = fmt.Sprintf("metal-bmc-kea-%d", time.Now().UnixNano())
		dir       = t.TempDir()
		leaseDir  = filepath.Join(dir, "leases")
		leaseFile = filepath.Join(leaseDir, "kea-leases4.csv")
		config    = filepath.Join(dir, "kea-dhcp4.conf")
	)

	for _, image := range []string{keaImage, clientImage} {
		if _, err := docker(t, "image", "inspect", image); err != nil {
			mustDocker(t, "pull", "--quiet", image)
		}
	}

	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := docker(t, "logs", name)
			t.Logf("kea logs:\n%s", logs)
		}
		_, _ = docker(t, "rm", "--force", name)
		_, _ = docker(t, "network", "rm", name)
	})

	// no other dhcp server or client can interfere in an own network
	mustDocker(t, "network", "create", "--internal", name)
	subnet, err := netip.ParsePrefix(mustDocker(t, "network", "inspect", "--format", "{{ (index .IPAM.Config 0).Subnet }}", name))
	require.NoError(t, err)

	require.NoError(t, os.Mkdir(leaseDir, 0755))
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, keaConfigTemplate, subnet, addToIP(subnet, 100), addToIP(subnet, 200)), 0644)) //nolint:gosec

	mustDocker(t, "run", "--detach", "--name", name, "--network", name,
		// since version 3.0 the lease files are only readable by the user and the group of kea
		"--user", fmt.Sprintf("0:%d", os.Getgid()),
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW",
		"--volume", config+":/etc/kea/kea-dhcp4.conf:ro",
		"--volume", leaseDir+":/var/lib/kea",
		"--entrypoint", "sh", keaImage,
		"-c", "mkdir -p /run/kea && exec kea-dhcp4 -c /etc/kea/kea-dhcp4.conf")
	require.Eventually(t, func() bool {
		logs, err := docker(t, "logs", name)
		return err == nil && strings.Contains(logs, "DHCP4_STARTED")
	}, 20*time.Second, 200*time.Millisecond, "kea did not start")

	readMacs := func() map[string]string {
		ls, err := ReadLeases(slog.Default(), leaseFile)
		require.NoError(t, err)

		macs := map[string]string{}
		for _, l := range ls.FilterActive() {
			ip, err := netip.ParseAddr(l.Ip)
			require.NoError(t, err)
			require.True(t, subnet.Contains(ip), "%s is not in %s", ip, subnet)
			require.Equal(t, 48*time.Hour, l.End.Sub(l.Begin))
			macs[l.Mac] = l.Ip
		}
		return macs
	}

	const (
		first  = "02:00:00:00:00:01"
		second = "02:00:00:00:00:02"
	)

	requestLease(t, name, first)

	// the lease carries a user context, which is json and thus contains quotes and maybe commas
	content, err := os.ReadFile(leaseFile)
	require.NoError(t, err)
	require.Contains(t, string(content), `"relay-agent-info"`)
	require.Contains(t, readMacs(), first)

	// wait for the cleanup, the lease must be readable all the time
	deadline := time.Now().Add(20 * time.Second)
	for {
		require.Contains(t, readMacs(), first)

		if _, err := os.Stat(leaseFile + keaSuffixPrevious); err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "kea did not clean up the lease file")
		time.Sleep(5 * time.Millisecond)
	}

	content, err = os.ReadFile(leaseFile)
	require.NoError(t, err)
	require.NotContains(t, string(content), first, "expected the lease to be moved out of the lease file")
	require.Contains(t, readMacs(), first)

	// leases from before and after the cleanup are combined
	requestLease(t, name, second)
	macs := readMacs()
	require.Len(t, macs, 2)
	require.Contains(t, macs, first)
	require.Contains(t, macs, second)
}

// requestLease requests a lease and sends relay agent information (option 82) along with it,
// which kea stores in the user context of the lease.
func requestLease(t *testing.T, network, mac string) {
	t.Helper()
	mustDocker(t, "run", "--rm", "--network", network, "--mac-address", mac,
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", clientImage,
		"udhcpc", "-i", "eth0", "-n", "-q", "-t", "5", "-T", "1", "-s", "/bin/true", "-x", "0x52:0104aabbccdd")
}

func addToIP(subnet netip.Prefix, n uint32) netip.Addr {
	ip := subnet.Masked().Addr().As4()
	binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(ip[:])+n)
	return netip.AddrFrom4(ip)
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(t, args...)
	require.NoError(t, err, "docker %s: %s", strings.Join(args, " "), out)
	return out
}

func docker(t *testing.T, args ...string) (string, error) {
	t.Helper()
	// not derived from the context of the test because this is already canceled during the cleanup
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
