package jellyfinweb

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	// ProtonMail's maintained fork of x/crypto/openpgp, whose copy is
	// deprecated and flagged unsafe (GO-2026-5932). Same functions; it also
	// rejects revoked or expired keys and signatures dated in the future.
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ulikunitz/xz"
)

// webPrefix is where the jellyfin-web package installs the web client.
const webPrefix = "usr/share/jellyfin/web/"

const (
	maxExtracted    = 512 << 20 // all files of the web client together
	maxExtractFiles = 20000
	maxSignature    = 64 << 10
	maxControlFile  = 16 << 20
)

// debMember is one member of a Debian package's ar archive.
type debMember struct {
	offset, size int64
}

// debArchive is a Debian package: an ar archive of debian-binary,
// control.tar[.xz|.gz] and data.tar[.xz|.gz], in this order, followed by
// members whose names start with "_" (_gpgorigin, the debsigs signature).
type debArchive struct {
	r       io.ReaderAt
	members map[string]debMember
	order   []string
}

// readDeb reads the member list of a Debian package of size bytes.
func readDeb(r io.ReaderAt, size int64) (*debArchive, error) {
	const magic = "!<arch>\n"
	head := make([]byte, len(magic))
	if _, err := r.ReadAt(head, 0); err != nil || string(head) != magic {
		return nil, errors.New("not a Debian package")
	}
	deb := &debArchive{r: r, members: map[string]debMember{}}
	for offset := int64(len(magic)); offset < size; {
		header := make([]byte, 60)
		if _, err := r.ReadAt(header, offset); err != nil {
			return nil, errors.New("truncated package header")
		}
		if string(header[58:60]) != "`\n" {
			return nil, errors.New("bad package member header")
		}
		name := strings.TrimSuffix(strings.TrimSpace(string(header[:16])), "/")
		n, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
		if err != nil || n < 0 || n > size-offset-60 {
			return nil, fmt.Errorf("bad size of package member %q", name)
		}
		if _, dup := deb.members[name]; dup {
			return nil, fmt.Errorf("package member %q twice", name)
		}
		deb.members[name] = debMember{offset: offset + 60, size: n}
		deb.order = append(deb.order, name)
		offset += 60 + n + n%2 // members are 2-byte aligned
	}
	// The layout dpkg requires; the signature covers the members' bytes, not
	// their names, so the names must be where they belong.
	if len(deb.order) < 3 || deb.order[0] != "debian-binary" || !strings.HasPrefix(deb.order[1], "control.tar") || !strings.HasPrefix(deb.order[2], "data.tar") {
		return nil, fmt.Errorf("unexpected package layout %q", deb.order)
	}
	for _, name := range deb.order[3:] {
		if !strings.HasPrefix(name, "_") {
			return nil, fmt.Errorf("unexpected package member %q", name)
		}
	}
	return deb, nil
}

func (d *debArchive) open(name string) *io.SectionReader {
	m := d.members[name]
	return io.NewSectionReader(d.r, m.offset, m.size)
}

// verifySignature checks the package's debsigs signature (_gpgorigin: a
// detached OpenPGP signature of debian-binary, control.tar.* and data.tar.*,
// concatenated) against keyring.
func (d *debArchive) verifySignature(keyring openpgp.EntityList) error {
	sig, ok := d.members["_gpgorigin"]
	if !ok {
		return errors.New("package is not signed")
	}
	if sig.size > maxSignature {
		return errors.New("package signature too large")
	}
	signed := io.MultiReader(d.open(d.order[0]), d.open(d.order[1]), d.open(d.order[2]))
	if _, err := openpgp.CheckDetachedSignature(keyring, signed, d.open("_gpgorigin"), nil); err != nil {
		return fmt.Errorf("bad package signature: %w", err)
	}
	version, err := io.ReadAll(io.LimitReader(d.open("debian-binary"), 16))
	if err != nil || string(version) != "2.0\n" {
		return fmt.Errorf("unsupported package format %q", version)
	}
	return nil
}

// tarMember opens the control or data archive (d.order[1] or [2]), which
// may be xz- or gzip-compressed or not.
func (d *debArchive) tarMember(name string) (*tar.Reader, error) {
	data := d.open(name)
	switch path.Ext(name) {
	case ".tar":
		return tar.NewReader(data), nil
	case ".xz":
		r, err := xz.NewReader(data)
		if err != nil {
			return nil, err
		}
		return tar.NewReader(r), nil
	case ".gz":
		r, err := gzip.NewReader(data)
		if err != nil {
			return nil, err
		}
		return tar.NewReader(r), nil
	}
	return nil, fmt.Errorf("unsupported package member %q", name)
}

// debControl is what the package's control archive says about it.
type debControl struct {
	Package string
	Version string // Debian version, e.g. 12.4+deb12
	// Sums are the MD5 sums of the web client's files, keyed by their path
	// below webPrefix. A configuration file (conffiles: config.json) has no
	// sum; it is listed with "" and covered by the package signature like
	// everything else.
	Sums map[string]string
}

// UpstreamVersion is the release the package was built from: the Debian
// version without epoch and Debian suffix ("1:12.4+deb12" -> "12.4").
func (c debControl) UpstreamVersion() string {
	v := c.Version
	if i := strings.Index(v, ":"); i >= 0 {
		v = v[i+1:]
	}
	if i := strings.IndexAny(v, "+-~"); i >= 0 {
		v = v[:i]
	}
	return v
}

// control reads the package's control file, md5sums and conffiles.
func (d *debArchive) control() (debControl, error) {
	c := debControl{Sums: map[string]string{}}
	tr, err := d.tarMember(d.order[1])
	if err != nil {
		return c, err
	}
	var conffiles []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return c, err
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name != "control" && name != "md5sums" && name != "conffiles" {
			continue
		}
		scanner := bufio.NewScanner(io.LimitReader(tr, maxControlFile))
		for scanner.Scan() {
			line := scanner.Text()
			switch name {
			case "control":
				if key, value, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, " ") {
					switch key {
					case "Package":
						c.Package = strings.TrimSpace(value)
					case "Version":
						c.Version = strings.TrimSpace(value)
					}
				}
			case "conffiles":
				conffiles = append(conffiles, strings.TrimPrefix(strings.TrimSpace(line), "/"))
			case "md5sums":
				sum, file, ok := strings.Cut(strings.TrimSpace(line), "  ")
				if rel, web := strings.CutPrefix(file, webPrefix); ok && web {
					c.Sums[rel] = strings.ToLower(sum)
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return c, err
		}
	}
	if len(c.Sums) == 0 {
		return c, errors.New("md5sums lists no web client files")
	}
	for _, file := range conffiles {
		if rel, web := strings.CutPrefix(file, webPrefix); web && rel != "" {
			if _, summed := c.Sums[rel]; !summed {
				c.Sums[rel] = ""
			}
		}
	}
	return c, nil
}

// extractWeb writes the web client's files from the data archive into dir,
// checking each against sums; every listed file must be there.
func (d *debArchive) extractWeb(dir string, sums map[string]string) error {
	tr, err := d.tarMember(d.order[2])
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		rel, web := strings.CutPrefix(strings.TrimPrefix(h.Name, "./"), webPrefix)
		if !web || rel == "" {
			continue
		}
		rel = strings.TrimSuffix(rel, "/")
		if path.Clean(rel) != rel || strings.ContainsAny(rel, `\:`) || !filepath.IsLocal(filepath.FromSlash(rel)) {
			return fmt.Errorf("unsafe path %q in package", h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			want, listed := sums[rel]
			if !listed {
				return fmt.Errorf("%s is not in md5sums", rel)
			}
			if len(seen) >= maxExtractFiles || total+h.Size > maxExtracted {
				return errors.New("web client too large")
			}
			total += h.Size
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeChecked(target, tr, h.Size, want); err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			seen[rel] = true
		default:
			return fmt.Errorf("unexpected entry %q in package (type %q)", h.Name, h.Typeflag)
		}
	}
	for rel := range sums {
		if !seen[rel] {
			return fmt.Errorf("%s is missing from the package", rel)
		}
	}
	return nil
}

// writeChecked writes a file of size bytes and checks its MD5 sum (none for a
// configuration file: wantMD5 "").
func writeChecked(target string, r io.Reader, size int64, wantMD5 string) error {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	sum := md5.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(r, size+1))
	if err == nil {
		err = f.Sync() // complete on disk before "current" names its folder
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != size {
		return errors.New("size differs from the archive header")
	}
	if got := hex.EncodeToString(sum.Sum(nil)); wantMD5 != "" && got != wantMD5 {
		return errors.New("checksum mismatch")
	}
	return nil
}

// readAllLimited reads r, failing beyond limit bytes.
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	var b bytes.Buffer
	n, err := io.Copy(&b, io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, fmt.Errorf("larger than %d bytes", limit)
	}
	return b.Bytes(), nil
}
