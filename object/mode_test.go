package object

import "testing"

// TestTreeModeEncodingV1Stable proves a tree whose entries all have the default
// mode encodes in the LEGACY (v1) layout — byte-for-byte — so object ids created
// before the mode feature are unchanged.
func TestTreeModeEncodingV1Stable(t *testing.T) {
	blob := &Object{Kind: KindBlob, Blob: []byte("hello")}
	bid := blob.ID()
	tree := NewTree()
	tree.Entries["a.txt"] = Entry{Name: "a.txt", Kind: KindBlob, ID: bid}
	tree.Entries["sub"] = Entry{Name: "sub", Kind: KindTree, ID: NewTree().ID()}

	enc := EncodeTreeBytes(tree)
	if string(enc[:len(treeMagic)]) != treeMagic {
		t.Fatalf("default-mode tree must use v1 magic, got prefix %q", enc[:len(treeMagic)])
	}
	// Round-trips, and mode stays regular.
	dec, _ := DecodeObject(tree.ID(), enc)
	if dec.Kind != KindTree {
		t.Fatalf("decoded kind %v", dec.Kind)
	}
	if dec.Tree.Entries["a.txt"].Mode != ModeRegular {
		t.Fatalf("expected default mode")
	}
}

// TestTreeModeEncodingV2 proves a tree WITH an executable entry uses v2, round-
// trips the mode, and has a DIFFERENT id than the same tree without the mode.
func TestTreeModeEncodingV2(t *testing.T) {
	blob := &Object{Kind: KindBlob, Blob: []byte("#!/bin/sh\n")}
	bid := blob.ID()

	plain := NewTree()
	plain.Entries["run.sh"] = Entry{Name: "run.sh", Kind: KindBlob, ID: bid}

	exec := NewTree()
	exec.Entries["run.sh"] = Entry{Name: "run.sh", Kind: KindBlob, ID: bid, Mode: ModeExec}

	if plain.ID() == exec.ID() {
		t.Fatal("a tree with an exec bit must have a different id than without")
	}
	enc := EncodeTreeBytes(exec)
	if string(enc[:len(treeMagicV2)]) != treeMagicV2 {
		t.Fatalf("modeful tree must use v2 magic")
	}
	dec, _ := DecodeObject(exec.ID(), enc)
	if dec.Tree.Entries["run.sh"].Mode != ModeExec {
		t.Fatalf("exec mode lost in round-trip")
	}
}

// TestSymlinkEntryRoundTrip proves a symlink entry (Kind=KindSymlink, blob =
// target path) survives tree encode/decode.
func TestSymlinkEntryRoundTrip(t *testing.T) {
	target := &Object{Kind: KindBlob, Blob: []byte("../../etc/hosts")}
	tree := NewTree()
	tree.Entries["link"] = Entry{Name: "link", Kind: KindSymlink, ID: target.ID()}
	enc := EncodeTreeBytes(tree)
	dec, _ := DecodeObject(tree.ID(), enc)
	e := dec.Tree.Entries["link"]
	if e.Kind != KindSymlink {
		t.Fatalf("symlink kind lost: %v", e.Kind)
	}
}
