// Package object implements content-addressed immutable objects.
//
// Objects are identified by a BLAKE3 hash of their encoded form. This gives
// content addressing: identical content always maps to the same id, so objects
// can be deduplicated and stored immutably. An object is either a Blob (file
// bytes), a Tree (a directory listing of named entries), or a Conflict.
package object

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"lukechampine.com/blake3"
)

// ID is a content-addressed object identifier (32-byte BLAKE3 digest).
type ID [32]byte

// String returns the lowercase hex encoding of the ID.
func (o ID) String() string { return hex.EncodeToString(o[:]) }

// IsZero reports whether the ID is the zero value (no object).
func (o ID) IsZero() bool { return o == ID{} }

// HexToID decodes a hex string into an ID.
func HexToID(s string) (ID, error) {
	var id ID
	b, err := hex.DecodeString(s)
	if err != nil {
		return id, err
	}
	if len(b) != len(id) {
		return id, fmt.Errorf("invalid object id length %d", len(b))
	}
	copy(id[:], b)
	return id, nil
}

const hashLen = 32

// Kind discriminates the type of an object.
type Kind uint8

// Object kinds.
const (
	KindBlob Kind = iota
	KindTree
	KindConflict
	// KindSymlink is a symbolic link. Its object content (the blob it points to) is
	// the LINK TARGET path (the bytes), so an existing blob of that string is
	// reused and dedup applies. The tree entry names the link.
	KindSymlink
)

func (k Kind) String() string {
	switch k {
	case KindBlob:
		return "blob"
	case KindTree:
		return "tree"
	case KindConflict:
		return "conflict"
	case KindSymlink:
		return "symlink"
	default:
		return "unknown"
	}
}

// Object is a decoded immutable object.
type Object struct {
	Kind     Kind
	Blob     []byte
	Tree     *Tree
	Conflict *Conflict
}

// ID computes and returns the content-addressed id of the object.
func (o *Object) ID() ID {
	return HashID(o, nil)
}

// HashID computes the content id of an object. The optional context is mixed
// into the hash so callers can namespace hashes if needed.
func HashID(o *Object, context []byte) ID {
	h := blake3.New(hashLen, context)
	// Hash writes go to an in-memory hasher and cannot fail; ignoring the
	// (always-nil) errors keeps the hash pipeline readable.
	_, _ = fmt.Fprintf(h, "%d\n", o.Kind)
	switch o.Kind {
	case KindBlob, KindSymlink:
		_, _ = fmt.Fprintf(h, "%d\n", len(o.Blob))
		_, _ = h.Write(o.Blob)
	case KindTree:
		o.Tree.encoded(h)
	case KindConflict:
		// The conflict body is written by the shared writer so the hash and the
		// stored encoding never drift; a path-less conflict keeps the legacy
		// body (stable ids), a path-bearing one uses the v2 body.
		writeConflictForHash(h, o.Conflict)
	}
	var out ID
	h.Sum(out[:0])
	return out
}

// Tree is a directory: a sorted map of entry name -> entry.
type Tree struct {
	Entries map[string]Entry
}

// Entry is a named child object inside a Tree.
type Entry struct {
	Name string
	ID   ID
	Kind Kind
	// Mode carries the executable bit for a regular file (ModeExec) and is zero
	// otherwise. It is encoded into the tree ONLY when the tree has at least one
	// non-default mode (see EncodeTreeBytes): a tree with all-default modes encodes
	// byte-for-byte as before, so existing object ids are preserved.
	Mode FileMode
}

// FileMode records the one attribute the object model tracks beyond content: the
// executable bit. Directories, symlinks and conflicts carry no mode (their Kind
// already distinguishes them).
type FileMode uint8

const (
	// ModeRegular is a plain non-executable file (the default; not encoded).
	ModeRegular FileMode = 0
	// ModeExec is a regular file with the executable bit set.
	ModeExec FileMode = 1
)

// NewTree returns an empty tree.
func NewTree() *Tree { return &Tree{Entries: map[string]Entry{}} }

// ID returns the content-addressed id of this tree.
func (t *Tree) ID() ID { return HashID(&Object{Kind: KindTree, Tree: t}, nil) }

// SortedEntries returns the entries in lexicographical order.
func (t *Tree) SortedEntries() []Entry {
	names := make([]string, 0, len(t.Entries))
	for n := range t.Entries {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Entry, 0, len(names))
	for _, n := range names {
		out = append(out, t.Entries[n])
	}
	return out
}

func (t *Tree) encoded(h interface{ Write([]byte) (int, error) }) {
	_, _ = fmt.Fprintf(h, "%d\n", len(t.Entries))
	modeful := t.hasModes()
	for _, e := range t.SortedEntries() {
		if modeful {
			_, _ = fmt.Fprintf(h, "%s\n%d\n%d\n%s\n", e.Name, e.Kind, e.Mode, hex.EncodeToString(e.ID[:]))
		} else {
			_, _ = fmt.Fprintf(h, "%s\n%d\n%s\n", e.Name, e.Kind, hex.EncodeToString(e.ID[:]))
		}
	}
}

// hasModes reports whether any entry carries a non-default file mode. If not, the
// tree is encoded in the LEGACY (v1) form so its id is unchanged.
func (t *Tree) hasModes() bool {
	for _, e := range t.Entries {
		if e.Mode != ModeRegular {
			return true
		}
	}
	return false
}

// BlobID computes the content id of raw bytes.
func BlobID(data []byte) ID {
	return HashID(&Object{Kind: KindBlob, Blob: data}, nil)
}

// EncodeObject serializes an object into its canonical byte form used for
// storage. It is the inverse of DecodeObject. Trees use the compact binary
// encoding; blob content is raw bytes.
func EncodeObject(o *Object) ([]byte, error) {
	switch o.Kind {
	case KindBlob, KindSymlink:
		return o.Blob, nil
	case KindTree:
		return EncodeTreeBytes(o.Tree), nil
	case KindConflict:
		return encodeConflictBytes(o.Conflict), nil
	default:
		return nil, fmt.Errorf("unsupported object kind %v", o.Kind)
	}
}

// DecodeObject parses the canonical byte form back into an Object. id is the
// content id the caller expects; it is recorded on the object so callers can
// sanity check. Trees are recognized by the presence of the compact binary
// encoding (whose first field is a varint); blob content is passed through.
func DecodeObject(id ID, payload []byte) (*Object, error) {
	// An empty payload is a valid empty BLOB (a 0-byte file). EncodeObject
	// returns o.Blob verbatim, so an empty blob encodes to zero bytes; decoding
	// must round-trip it. (Rejecting it broke snapshots that contain empty
	// files, e.g. the VM boot-support stubs.)
	if len(payload) == 0 {
		return &Object{Kind: KindBlob, Blob: []byte{}}, nil
	}
	// Detect known magic headers in order: conflict (either form) first, then
	// tree. IsConflictPayload recognizes both the legacy v1 and path-bearing v2
	// conflict headers.
	p := string(payload)
	if IsConflictPayload(payload) {
		return &Object{Kind: KindConflict, Conflict: decodeConflictBytes(payload)}, nil
	}
	if strings.HasPrefix(p, treeMagicV2) {
		return &Object{Kind: KindTree, Tree: decodeTree(payload[len(treeMagicV2):], true)}, nil
	}
	if strings.HasPrefix(p, treeMagic) {
		return &Object{Kind: KindTree, Tree: DecodeTreeBytes(payload[len(treeMagic):])}, nil
	}
	return &Object{Kind: KindBlob, Blob: payload}, nil
}

const treeMagic = "easyvcs-tree-v1"
const treeMagicV2 = "easyvcs-tree-v2"

// EncodeTreeBytes binary-encodes a tree (compact: varint count + per-entry
// name/kind/id). It replaces the old line-text form which bloat for trees with
// many files. The encoded payload is prefixed with the treeMagic marker so a
// blob can be distinguished from a tree without ambiguity.
//
// A tree where EVERY entry has the default mode encodes with the v1 magic and the
// exact legacy layout, so its id is byte-identical to before this feature. Only a
// tree that carries a non-default file mode (the executable bit) uses the v2
// magic and the extra per-entry mode byte.
func EncodeTreeBytes(t *Tree) []byte {
	entries := t.SortedEntries()
	modeful := t.hasModes()
	magic := treeMagic
	if modeful {
		magic = treeMagicV2
	}
	size := 4 + len(magic)
	for _, e := range entries {
		size += len(e.Name) + 1 + 32
		if modeful {
			size++
		}
	}
	buf := make([]byte, 0, size)
	buf = append(buf, magic...)
	buf = appendUvarint(buf, uint64(len(entries)))
	for _, e := range entries {
		buf = appendUvarint(buf, uint64(len(e.Name)))
		buf = append(buf, e.Name...)
		buf = append(buf, byte(e.Kind))
		if modeful {
			buf = append(buf, byte(e.Mode))
		}
		buf = append(buf, e.ID[:]...)
	}
	return buf
}

// DecodeTreeBytes decodes a binary tree. It expects the payload WITHOUT the
// treeMagic prefix (callers strip it after detection). It accepts BOTH the v1
// (no mode) and v2 (mode byte per entry) layouts.
func DecodeTreeBytes(payload []byte) *Tree {
	return decodeTree(payload, false)
}

func decodeTree(payload []byte, withMode bool) *Tree {
	t := NewTree()
	n, off := readUvarint(payload)
	for i := 0; i < int(n); i++ {
		ln, adv := readUvarint(payload[off:])
		off += adv
		need := int(ln) + 1 + 32
		if withMode {
			need++
		}
		if off+need > len(payload) {
			return t
		}
		name := string(payload[off : off+int(ln)])
		off += int(ln)
		kind := Kind(payload[off])
		off++
		var mode FileMode
		if withMode {
			mode = FileMode(payload[off])
			off++
		}
		var id ID
		copy(id[:], payload[off:off+32])
		off += 32
		t.Entries[name] = Entry{Name: name, Kind: kind, ID: id, Mode: mode}
	}
	return t
}

func appendUvarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func readUvarint(data []byte) (uint64, int) {
	var v uint64
	var shift uint
	var i int
	for i < len(data) {
		b := data[i]
		if b < 0x80 {
			v |= uint64(b) << shift
			return v, i + 1
		}
		v |= uint64(b&0x7f) << shift
		shift += 7
		i++
	}
	return v, len(data)
}

// BlobToString is a small helper used for debug rendering of blob contents.
func BlobToString(data []byte) string {
	return strings.TrimRight(string(data), "\n")
}

// RandomRevisionID returns a random 16-byte revision id encoded as 32 hex chars.
// revision ids are generated once and never change (content-independent), unlike
// object ids which are derived from content.
func RandomRevisionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
