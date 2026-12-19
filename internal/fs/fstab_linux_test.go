package fs

import "testing"

func TestParseLinuxFstab(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		fstab      string
		target     string
		wantPort   int
		wantSoft   bool
		wantNolock bool
		wantOK     bool
	}{
		{"user_with_port", "127.0.0.1:/ /n nfs vers=3,port=19490,soft,nolock,user,noauto 0 0\n", "/n", 19490, true, true, true},
		{"users_no_port", "127.0.0.1:/ /n nfs vers=3,users,noauto 0 0\n", "/n", 0, false, false, true},
		{"escaped_target", "127.0.0.1:/ /my\\040n nfs vers=3,user,soft,port=20490 0 0\n", "/my n", 20490, true, false, true},
		{"commented", "# 127.0.0.1:/ /n nfs user 0 0\n", "/n", 0, false, false, false},
		{"missing_user", "127.0.0.1:/ /n nfs vers=3,noauto 0 0\n", "/n", 0, false, false, false},
		{"priv_port_ignored", "127.0.0.1:/ /n nfs vers=3,user,port=80 0 0\n", "/n", 0, false, false, true},
		{"overrides_revoke", "127.0.0.1:/ /n nfs vers=3,user,soft,hard,nolock,lock 0 0\n", "/n", 0, false, false, true},
		{"soft_after_hard", "127.0.0.1:/ /n nfs vers=3,user,hard,soft,nolock 0 0\n", "/n", 0, true, true, true},
		{"defaults_revokes_user", "127.0.0.1:/ /n nfs vers=3,user,defaults,soft,nolock 0 0\n", "/n", 0, false, false, false},
	} {
		port, soft, nolock, ok := parseLinuxFstab([]byte(tc.fstab), tc.target)
		if ok != tc.wantOK || port != tc.wantPort || soft != tc.wantSoft || nolock != tc.wantNolock {
			t.Errorf("%s: parseLinuxFstab = (%d, %v, %v, %v), want (%d, %v, %v, %v)",
				tc.name, port, soft, nolock, ok, tc.wantPort, tc.wantSoft, tc.wantNolock, tc.wantOK)
		}
	}
}
