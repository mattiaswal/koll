package qemu

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// The root hash is the GUIDs of the first two partitions, written the
// way sfdisk prints them, without dashes and in lower case.
func TestRootHash(t *testing.T) {
	disk := make([]byte, 4*512)
	hdr := disk[512:]
	copy(hdr, "EFI PART")
	binary.LittleEndian.PutUint64(hdr[72:], 2)   // entries start at sector 2
	binary.LittleEndian.PutUint32(hdr[80:], 4)   // number of entries
	binary.LittleEndian.PutUint32(hdr[84:], 128) // size of an entry
	// 58EE7443-4F5F-51F7-67A7-5A2C658727C7 and BA5BDD58-CF3A-0356-A4C0-FEE762143EAA
	// as they are stored, with the first three fields little endian.
	copy(disk[2*512+16:], []byte{0x43, 0x74, 0xee, 0x58, 0x5f, 0x4f, 0xf7, 0x51, 0x67, 0xa7, 0x5a, 0x2c, 0x65, 0x87, 0x27, 0xc7})
	copy(disk[2*512+128+16:], []byte{0x58, 0xdd, 0x5b, 0xba, 0x3a, 0xcf, 0x56, 0x03, 0xa4, 0xc0, 0xfe, 0xe7, 0x62, 0x14, 0x3e, 0xaa})

	path := filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(path, disk, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := rootHash(path)
	want := "58ee74434f5f51f767a75a2c658727c7ba5bdd58cf3a0356a4c0fee762143eaa"
	if err != nil || got != want {
		t.Fatalf("rootHash = %q, %v, want %q", got, err, want)
	}

	os.WriteFile(path, make([]byte, 4*512), 0o600)
	if _, err := rootHash(path); err == nil {
		t.Fatal("a disk without GPT gave a root hash")
	}
}

// An image given relative to where the tool is started is found from
// the directory the disks of the VMs are made in, which is another.
func TestImagePathIsMadeAbsolute(t *testing.T) {
	if !exists("/usr/share/OVMF/OVMF_CODE_4M.fd") {
		t.Skip("no OVMF firmware")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "infix.qcow2"), []byte("QFI\xfb"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	img, err := findImage("infix.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	// The temporary directory may itself be reached through a link.
	if want, _ := filepath.Abs("infix.qcow2"); img.disk != want || !filepath.IsAbs(img.disk) {
		t.Fatalf("disk %q, want %q", img.disk, want)
	}
}
