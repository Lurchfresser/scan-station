package main

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writePage legt eine weisse A4-Seite mit 100 dpi an. Mit text=true kommt
// ein Block "Schrift" dazu, dust setzt einzelne dunkle Pixel (Staub).
func writePage(t *testing.T, dir, name string, text bool, dust int) string {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 827, 1169))
	for i := range img.Pix {
		img.Pix[i] = 245
	}
	if text {
		// Zwei Zeilen "Text" aus 2-px-Strichen.
		for line := 0; line < 2; line++ {
			y0 := 300 + line*30
			for x := 150; x < 650; x += 6 {
				for y := y0; y < y0+12; y++ {
					img.SetGray(x, y, color.Gray{20})
					img.SetGray(x+1, y, color.Gray{20})
				}
			}
		}
	}
	for i := 0; i < dust; i++ {
		img.SetGray(200+i*37, 500+i*23, color.Gray{0})
	}
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBlankDetection(t *testing.T) {
	dir := t.TempDir()
	blank := writePage(t, dir, "blank.png", false, 15)
	text := writePage(t, dir, "text.png", true, 0)

	if b, cells, err := isBlank(blank, 300, defaultBlankMaxCells); err != nil || !b {
		t.Fatalf("leere Seite mit Staub nicht als leer erkannt: %d Zellen, %v", cells, err)
	}
	if b, cells, err := isBlank(text, 300, defaultBlankMaxCells); err != nil || b {
		t.Fatalf("Seite mit Text als leer erkannt: %d Zellen, %v", cells, err)
	}

	img, _ := loadPNG(text)
	st := pageStats(img, 300)
	if st.InkCells < 20 || st.DarkPerMil <= 0 || st.MinGray != 20 || st.MeanGray >= 245 {
		t.Fatalf("unplausible Kennzahlen: %+v", st)
	}
}

func TestSplitDocs(t *testing.T) {
	isB := func(p string) bool { return p[0] == '_' }
	cases := []struct {
		in   []string
		want [][]string
		seps int
	}{
		{[]string{"a1", "a2", "_", "b1", "_", "c1", "c2"}, [][]string{{"a1", "a2"}, {"b1"}, {"c1", "c2"}}, 2},
		// Trennblatt vorne, hinten und doppelt: keine leeren Dokumente.
		{[]string{"_", "a1", "_", "_", "b1", "_"}, [][]string{{"a1"}, {"b1"}}, 4},
		{[]string{"a1"}, [][]string{{"a1"}}, 0},
		{[]string{"_", "_"}, nil, 2},
	}
	for _, c := range cases {
		got, seps, dropped := splitSheets(singleSheets(c.in), isB)
		if !reflect.DeepEqual(got, c.want) || seps != c.seps || dropped != 0 {
			t.Errorf("splitSheets(%v) = %v, %d, %d; erwartet %v, %d", c.in, got, seps, dropped, c.want, c.seps)
		}
	}
}

func TestSplitSheetsDuplex(t *testing.T) {
	isB := func(p string) bool { return p[0] == '_' }
	// Stapel: Dokument A doppelseitig (2 Blatt), Trennblatt, Dokument B
	// einseitig (2 Blatt, leere Rueckseiten), Trennblatt, Dokument C mit
	// einem doppelseitigen und einem einseitigen Blatt.
	fronts := []string{"a1", "a3", "_s1", "b1", "b2", "_s2", "c1", "c3"}
	// Umgedreht gescannt: Rueckseite des letzten Blatts zuerst.
	backs := []string{"_c3r", "c2", "_s2r", "_b2r", "_b1r", "_s1r", "a4", "a2"}
	sheets, ok := pairSheets(fronts, backs)
	if !ok {
		t.Fatal("Anzahlen gleich, ok erwartet")
	}
	docs, seps, dropped := splitSheets(sheets, isB)
	want := [][]string{{"a1", "a2", "a3", "a4"}, {"b1", "b2"}, {"c1", "c2", "c3"}}
	if !reflect.DeepEqual(docs, want) || seps != 2 || dropped != 3 {
		t.Fatalf("splitSheets = %v, %d, %d", docs, seps, dropped)
	}

	// Eine leere Vorderseite mit bedruckter Rueckseite trennt nicht.
	docs, seps, _ = splitSheets([][]string{{"a1", "a2"}, {"_x", "a3"}}, isB)
	if len(docs) != 1 || seps != 0 || !reflect.DeepEqual(docs[0], []string{"a1", "a2", "a3"}) {
		t.Fatalf("leere Vorderseite: %v, %d", docs, seps)
	}
}

func TestPairSheetsMismatch(t *testing.T) {
	sheets, ok := pairSheets([]string{"f1", "f2", "f3"}, []string{"b2", "b1"})
	want := [][]string{{"f1", "b1"}, {"f2", "b2"}, {"f3"}}
	if ok || !reflect.DeepEqual(sheets, want) {
		t.Fatalf("pairSheets = %v, %v", sheets, ok)
	}
}

func TestDocBases(t *testing.T) {
	got := docBases([]string{"Rechnung", "Brief", "Rechnung"}, 5, "2026-12-03_1400")
	want := []string{
		"Rechnung_2026-12-03_1400",
		"Brief_2026-12-03_1400",
		"Rechnung_2026-12-03_1400_2",
		"scan_2026-12-03_1400",
		"scan_2026-12-03_1400_2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("docBases = %v", got)
	}
	if got := docBases([]string{"a", "b", "c"}, 1, "x"); !reflect.DeepEqual(got, []string{"a_x"}) {
		t.Fatalf("mehr Namen als Dokumente: %v", got)
	}
}

func TestSplitNames(t *testing.T) {
	got := splitNames("Rechnung Strom\r\n\r\n Kontoauszug ; Ärztebrief Müller\n???\nGroße Straße (2026)/März")
	want := []string{"Rechnung_Strom", "Kontoauszug", "Aerztebrief_Mueller", "scan", "Grosse_Strasse_2026_Maerz"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitNames = %v", fmt.Sprint(got))
	}
	for _, n := range got {
		if !validPrefix.MatchString(n) {
			t.Fatalf("%q ist kein gueltiger Name", n)
		}
	}
	long := cleanName("Überweisungsbestätigung der Krankenkasse")
	if len(long) > 32 || !validPrefix.MatchString(long) {
		t.Fatalf("zu lang oder ungueltig: %q", long)
	}
}

func TestCountWarning(t *testing.T) {
	if countWarning(5, 0, false) != "" || countWarning(5, 5, true) != "" {
		t.Fatal("ohne Abweichung keine Warnung erwartet")
	}
	if w := countWarning(4, 5, true); !strings.Contains(w, "nur 4 Vorderseiten") {
		t.Fatalf("zu wenig: %q", w)
	}
	if w := countWarning(6, 5, false); !strings.Contains(w, "6 Seiten") {
		t.Fatalf("zu viel: %q", w)
	}
}
