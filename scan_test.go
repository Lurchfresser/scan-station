package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTools legt scanimage und img2pdf als Shell-Skripte in den PATH.
// scanimage liefert pro Aufruf so viele Seiten, wie in counts steht
// (0 = Papierstau ohne Seite).
func fakeTools(t *testing.T, counts []int, pdfFails bool) {
	t.Helper()
	bin := t.TempDir()
	state := filepath.Join(bin, "calls")
	var list []string
	for _, c := range counts {
		list = append(list, string(rune('0'+c)))
	}
	scan := `#!/bin/sh
pattern=""; start=1
for a in "$@"; do
  case "$a" in
    --batch=*) pattern="${a#--batch=}";;
    --batch-start=*) start="${a#--batch-start=}";;
  esac
done
n=$(cat "` + state + `" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "` + state + `"
set -- ` + strings.Join(list, " ") + `
shift $((n-1)); count=${1:-0}
if [ "$count" -eq 0 ]; then echo "scanimage: sane_start: Document feeder jammed" >&2; exit 1; fi
i=0
while [ $i -lt $count ]; do
  echo "Scanning page $((start+i))" >&2
  printf 'png' > "$(printf "$pattern" $((start+i)))"
  i=$((i+1))
done
echo "scanimage: sane_start: Document feeder out of documents" >&2
exit 7
`
	pdf := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = -o ] && touch \"$2\"; shift; done\n"
	if pdfFails {
		pdf = "#!/bin/sh\necho kaputt >&2\nexit 1\n"
	}
	for name, body := range map[string]string{"scanimage": scan, "img2pdf": pdf} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func testStation(t *testing.T) (*Station, User) {
	cfg := defaultConfig()
	cfg.DataDir = t.TempDir()
	u := User{ID: "anna", Name: "Anna", Target: "download"}
	cfg.Users = []User{u}
	return NewStation(cfg), u
}

func waitFor(t *testing.T, st *Station, what string, cond func(Job) bool) Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if j := st.Snapshot(); cond(j) {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Zeitüberschreitung beim Warten auf %s: %+v", what, st.Snapshot())
	return Job{}
}

func TestDuplexRetryBacks(t *testing.T) {
	// Vorderseiten 3, Rueckseiten: Stau, dann 2 (Doppeleinzug), dann 3.
	fakeTools(t, []int{3, 0, 2, 3}, false)
	st, u := testStation(t)
	opts := ScanOptions{Mode: "True Gray", Resolution: 200, Source: sourceADF, Output: outputPDF,
		Duplex: true, Names: []string{"brief"}}
	if err := st.Start(u, opts); err != nil {
		t.Fatal(err)
	}

	waitFor(t, st, "Umdrehen", func(j Job) bool { return j.Waiting && j.FlipProblem == "" })
	if st.DuplexAction(u.ID, duplexAccept) {
		t.Fatal("ohne Rückseiten darf nichts behalten werden")
	}
	st.DuplexAction(u.ID, duplexContinue)

	j := waitFor(t, st, "Stau-Meldung", func(j Job) bool { return j.Waiting && j.FlipProblem != "" })
	if j.CanAccept || !strings.Contains(j.FlipProblem, "Papierstau") {
		t.Fatalf("Stau: %+v", j)
	}
	st.DuplexAction(u.ID, duplexContinue)

	j = waitFor(t, st, "Anzahl-Meldung", func(j Job) bool { return j.Waiting && j.CanAccept })
	if !strings.Contains(j.FlipProblem, "3 Vorderseiten, aber 2 Rückseiten") {
		t.Fatalf("Anzahl: %+v", j)
	}
	st.DuplexAction(u.ID, duplexContinue)

	j = waitFor(t, st, "Ende", func(j Job) bool { return j.State == StateDone || j.State == StateError })
	if j.State != StateDone || j.Pages != 6 || strings.Contains(j.Note, "Achtung") {
		t.Fatalf("Ergebnis: %+v", j)
	}
}

func TestRescuePagesWhenPDFFails(t *testing.T) {
	fakeTools(t, []int{2}, true)
	st, u := testStation(t)
	opts := ScanOptions{Mode: "True Gray", Resolution: 200, Source: sourceADF, Output: outputPDF,
		Names: []string{"brief"}}
	if err := st.Start(u, opts); err != nil {
		t.Fatal(err)
	}
	j := waitFor(t, st, "Ende", func(j Job) bool { return j.State == StateDone || j.State == StateError })
	if j.State != StateError || !strings.Contains(j.Note, "nicht verloren") {
		t.Fatalf("Ergebnis: %+v", j)
	}
	files, _ := filepath.Glob(filepath.Join(st.cfg.DataDir, u.ID, "brief_*_seiten_s00*.png"))
	if len(files) != 2 {
		t.Fatalf("gesicherte Seiten: %v", files)
	}
}
