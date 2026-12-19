package fs

import (
	"path"
	"strconv"
	"strings"
)

func unescapeMountinfoField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) &&
			s[i+1] >= '0' && s[i+1] <= '7' &&
			s[i+2] >= '0' && s[i+2] <= '7' &&
			s[i+3] >= '0' && s[i+3] <= '7' {
			v := (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0')
			b.WriteByte(v)
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseLinuxFstab parses a user-mountable loopback NFS entry for target from fstab.
func parseLinuxFstab(fstab []byte, target string) (port int, hasSoft, hasNolock, ok bool) {
	want := path.Clean(target)
	for line := range strings.SplitSeq(string(fstab), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[0] != "127.0.0.1:/" || path.Clean(unescapeMountinfoField(fields[1])) != want || fields[2] != "nfs" {
			continue
		}
		var isUser, soft, nolock bool
		var p int
		for opt := range strings.SplitSeq(fields[3], ",") {
			switch {
			case opt == "user" || opt == "users":
				isUser = true
			case opt == "nouser" || opt == "nousers" || opt == "defaults":
				isUser = false
			case opt == "soft":
				soft = true
			case opt == "hard":
				soft = false
			case opt == "nolock":
				nolock = true
			case opt == "lock":
				nolock = false
			case strings.HasPrefix(opt, "port="):
				if v, err := strconv.Atoi(strings.TrimPrefix(opt, "port=")); err == nil && v >= 1024 && v <= 65535 {
					p = v
				}
			}
		}
		if isUser {
			return p, soft, nolock, true
		}
	}
	return 0, false, false, false
}
