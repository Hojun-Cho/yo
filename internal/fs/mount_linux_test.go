//go:build linux && !android

package fs

import "testing"

func TestLinuxNFSMountPort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		mountinfo string
		wantPort  int
		wantOK    bool
	}{
		{
			name:      "default_port_2049_omitted",
			mountinfo: "42 1 0:38 / /n rw,relatime - nfs 127.0.0.1:/ rw,vers=3,proto=tcp,addr=127.0.0.1\n",
			wantPort:  2049,
			wantOK:    true,
		},
		{
			name:      "explicit_port",
			mountinfo: "42 1 0:38 / /n rw,relatime - nfs 127.0.0.1:/ rw,vers=3,proto=tcp,port=19490,addr=127.0.0.1\n",
			wantPort:  19490,
			wantOK:    true,
		},
		{
			name:      "invalid_priv_port",
			mountinfo: "42 1 0:38 / /n rw,relatime - nfs 127.0.0.1:/ rw,vers=3,proto=tcp,port=80,addr=127.0.0.1\n",
			wantPort:  0,
			wantOK:    false,
		},
		{
			name:      "missing_vers",
			mountinfo: "42 1 0:38 / /n rw,relatime - nfs 127.0.0.1:/ rw,proto=tcp,addr=127.0.0.1\n",
			wantPort:  0,
			wantOK:    false,
		},
	} {
		got, ok := linuxNFSMountPort([]byte(tc.mountinfo), "/n")
		if ok != tc.wantOK || got != tc.wantPort {
			t.Errorf("%s: linuxNFSMountPort = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.wantPort, tc.wantOK)
		}
	}
}
