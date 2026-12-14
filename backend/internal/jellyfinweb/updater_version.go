package jellyfinweb

import (
	"os"
	"strconv"
	"strings"
)

// writeAtomic replaces name with data, complete on disk before the switch.
func writeAtomic(name string, data []byte) error {
	tmp := name + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// parseVersion reads "12.4" or "12.4.1".
func parseVersion(s string) ([]int, bool) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, false
	}
	v := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return nil, false
		}
		v[i] = n
	}
	return v, true
}

func mustParse(s string) []int {
	v, _ := parseVersion(s)
	if v == nil {
		return []int{-1, -1, -1}
	}
	return v
}

// newer tells whether version a is later than b.
func newer(a, b []int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
