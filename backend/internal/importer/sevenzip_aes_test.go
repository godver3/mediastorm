package importer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"strings"
	"testing"
	"time"
)

// aesProps builds 7z AES coder properties: cycles power, 16-byte salt, 16-byte IV.
func aesProps(cycles byte) []byte {
	props := []byte{0xc0 | cycles, 0xff}
	return append(props, make([]byte, 32)...)
}

func TestDerive7zAESInfoRejectsExcessiveCycles(t *testing.T) {
	for _, cycles := range []byte{25, 40, 0x3e} {
		start := time.Now()
		_, err := derive7zAESInfo("pw", aesProps(cycles))
		if err == nil {
			t.Fatalf("cycles %d: derivation accepted", cycles)
		}
		if !IsNonRetryable(err) {
			t.Fatalf("cycles %d: error %v is retryable; the import would loop on it", cycles, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("cycles %d: rejection took %v", cycles, d)
		}
	}
}

func TestDerive7zAESInfoAcceptsValidCycles(t *testing.T) {
	// 19 is what 7-Zip writes; 0x3f means the key is the raw salt+password.
	for _, cycles := range []byte{0, 19, 0x3f} {
		info, err := derive7zAESInfo("pw", aesProps(cycles))
		if err != nil {
			t.Fatalf("cycles %d: %v", cycles, err)
		}
		if len(info.key) != 32 || len(info.iv) != 16 {
			t.Fatalf("cycles %d: key=%d iv=%d", cycles, len(info.key), len(info.iv))
		}
	}
}

// withEncodedHeaderCycles returns the encrypted-header fixture with the
// header's AES cycle power set to cycles and both start-header CRCs fixed,
// so the archive gets as far as key derivation.
func withEncodedHeaderCycles(t *testing.T, cycles byte) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/password-store.7z")
	if err != nil {
		t.Fatal(err)
	}
	// Coder record: flags 0x24 (4-byte method ID, has properties), the AES
	// method ID, the properties size, then the first property byte whose low
	// six bits are the cycles power.
	marker := append([]byte{0x24}, sevenZipAESMethodID...)
	i := bytes.LastIndex(data, marker)
	if i < 0 {
		t.Fatal("AES coder not found in fixture")
	}
	p := i + len(marker) + 1
	if cycles != 0 {
		data[p] = data[p]&0xc0 | cycles
	}
	next := int64(binary.LittleEndian.Uint64(data[12:])) + 32
	binary.LittleEndian.PutUint32(data[28:], crc32.ChecksumIEEE(data[next:]))
	binary.LittleEndian.PutUint32(data[8:], crc32.ChecksumIEEE(data[12:32]))
	return data
}

// A crafted archive whose encrypted header asks for 2^62 key-derivation rounds
// must fail fast instead of hanging the import. The header is decrypted by the
// sevenzip library, so this covers its cap (v1.6.3+); derive7zAESInfo's own
// cap is covered above.
func TestParse7zHeadersRejectsCraftedAESCycles(t *testing.T) {
	// Control: the CRC rewrite alone leaves a valid archive.
	data := withEncodedHeaderCycles(t, 0)
	if _, err := parse7zHeaders(bytes.NewReader(data), int64(len(data)), "test-password"); err != nil {
		t.Fatalf("fixture with rewritten CRCs no longer opens: %v", err)
	}

	data = withEncodedHeaderCycles(t, 0x3e)
	done := make(chan error, 1)
	go func() {
		_, err := parse7zHeaders(bytes.NewReader(data), int64(len(data)), "test-password")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cycles power exceeds maximum") {
			t.Fatalf("err = %v, want the library's cycles cap", err)
		}
		if !IsNonRetryable(err) {
			t.Fatalf("err = %v is retryable; every retry would fetch the header again", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("parse7zHeaders hangs on a header asking for 2^62 AES cycles")
	}
}

func TestSevenZipKeyCacheLimitsDistinctDerivations(t *testing.T) {
	keys := newSevenZipKeyCache("pw")
	props := func(saltByte byte) []byte {
		// cycles 0, 1-byte salt, 16-byte IV
		p := []byte{0xc0, 0x0f, saltByte}
		return append(p, make([]byte, 16)...)
	}
	first, err := keys.derive(props(1))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		again, err := keys.derive(props(1))
		if err != nil || !bytes.Equal(again.key, first.key) {
			t.Fatalf("repeated salt: err=%v, key reused=%v", err, err == nil && bytes.Equal(again.key, first.key))
		}
	}
	for salt := byte(2); salt <= max7zAESDerivations; salt++ {
		if _, err := keys.derive(props(salt)); err != nil {
			t.Fatalf("salt %d: %v", salt, err)
		}
	}
	_, err = keys.derive(props(max7zAESDerivations + 1))
	if err == nil || !IsNonRetryable(err) {
		t.Fatalf("derivation %d: err = %v, want a non-retryable limit error", max7zAESDerivations+1, err)
	}
}

type failingReaderAt struct{ err error }

func (f failingReaderAt) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestParse7zHeadersRejectsOverlongPasswordBeforeReading(t *testing.T) {
	long := strings.Repeat("p", max7zPasswordUTF16+1)
	_, err := parse7zHeaders(failingReaderAt{err: errors.New("read must not happen")}, 1<<20, long)
	if err == nil || !IsNonRetryable(err) || !strings.Contains(err.Error(), "password") {
		t.Fatalf("err = %v, want a non-retryable password length error", err)
	}
	if _, err := derive7zAESInfo(long, aesProps(0)); err == nil || !IsNonRetryable(err) {
		t.Fatalf("derive7zAESInfo with an overlong password: err = %v", err)
	}
}

func TestParse7zHeadersKeepsReadFailuresRetryable(t *testing.T) {
	_, err := parse7zHeaders(failingReaderAt{err: errors.New("article missing")}, 1<<20, "")
	if err == nil {
		t.Fatal("parse7zHeaders succeeded on a failing reader")
	}
	if IsNonRetryable(err) {
		t.Fatalf("err = %v: a read failure must stay retryable", err)
	}

	data, err := os.ReadFile("testdata/password-store.7z")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parse7zHeaders(bytes.NewReader(data), int64(len(data)), "wrong-password"); err == nil || !IsNonRetryable(err) {
		t.Fatalf("wrong password: err = %v, want non-retryable", err)
	}
}
