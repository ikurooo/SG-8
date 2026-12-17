package files

import "testing"

// legal is written out by hand on purpose: it is an independent copy of the
// table in docs/files-record.md, so a typo in status.go is caught here.
var legal = map[[2]Status]bool{
	{Uploading, Uploaded}:     true,
	{Uploaded, Compressing}:   true,
	{Failed, Compressing}:     true,
	{Compressing, Compressed}: true,
	{Compressing, StoredRaw}:  true,
	{Compressing, Failed}:     true,
	{Compressed, Restoring}:   true,
	{Restoring, Restored}:     true,
	{Restoring, Compressed}:   true,
	{Restored, Compressed}:    true,
}

func TestEveryPairIsLegalOrRejected(t *testing.T) {
	for _, from := range All {
		for _, to := range All {
			want := legal[[2]Status{from, to}] || to == Deleting
			if got := CanTransition(from, to); got != want {
				t.Errorf("%s -> %s: got %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestDeletingIsAbsorbing(t *testing.T) {
	for _, to := range All {
		if to != Deleting && CanTransition(Deleting, to) {
			t.Errorf("DELETING -> %s must not be allowed", to)
		}
	}
	if !CanTransition(Deleting, Deleting) {
		t.Error("DELETING -> DELETING must be allowed so a delete can be retried")
	}
}

func TestNothingEntersUploading(t *testing.T) {
	// UPLOADING is created by a conditional put, never by a transition.
	if len(Sources(Uploading)) != 0 {
		t.Errorf("Sources(Uploading) = %v, want empty", Sources(Uploading))
	}
}

func TestClaimSources(t *testing.T) {
	got := Sources(Compressing)
	if len(got) != 2 || got[0] != Uploaded || got[1] != Failed {
		t.Errorf("Sources(Compressing) = %v, want [UPLOADED FAILED]", got)
	}
	for _, s := range got {
		if s == Deleting {
			t.Error("Claim must not accept DELETING (D2)")
		}
	}
}

func TestSourcesReturnsCopy(t *testing.T) {
	s := Sources(Compressing)
	s[0] = Deleting
	if Sources(Compressing)[0] != Uploaded {
		t.Error("Sources must return a copy, not the internal slice")
	}
}

func TestParse(t *testing.T) {
	for _, s := range All {
		if got, err := Parse(string(s)); err != nil || got != s {
			t.Errorf("Parse(%q) = %v, %v", s, got, err)
		}
	}
	for _, bad := range []string{"", "uploaded", "DONE"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
}
