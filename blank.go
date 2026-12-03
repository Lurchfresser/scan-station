package main

import (
	"image"
	"image/color"
	"image/png"
	"os"
)

// Erkennung leerer Seiten: Die Seite wird in Zellen von 2 mm geteilt. Eine
// Zelle zaehlt als beschrieben, wenn mindestens 3 % ihrer Pixel dunkel sind.
// Schrift und Striche fuellen Zellen dicht, Staubkoerner und Flecken nur
// duenn. Ein kurzes Wort belegt schon mehrere Zellen, deshalb gilt eine
// Seite erst bei hoechstens Config.BlankMaxCells beschriebenen Zellen als
// leer. Den passenden Wert liefert `scan-station -calibrate`.
const (
	blankCellMM     = 2.0
	blankCellInk    = 0.03
	blankMarginPerc = 6   // Rand weglassen: Blattkante, Lochung, Einzugsspuren
	blankDark       = 128 // Grauwert, unter dem ein Pixel als dunkel gilt

	defaultBlankMaxCells = 2
)

// PageStats beschreibt, wie viel auf einer Seite zu sehen ist.
type PageStats struct {
	InkCells   int     // beschriebene Zellen, das eigentliche Kriterium
	DarkPerMil float64 // Anteil dunkler Pixel in Promille (ohne Rand)
	MeanGray   float64 // mittlerer Grauwert 0..255 (ohne Rand)
	MinGray    uint8   // dunkelstes Pixel (ohne Rand)
}

func loadPNG(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}

// isBlank prueft, ob eine gescannte Seite praktisch leer ist. dpi ist die
// Scanaufloesung, daraus ergibt sich die Zellgroesse in Pixeln.
func isBlank(path string, dpi, maxCells int) (bool, int, error) {
	img, err := loadPNG(path)
	if err != nil {
		return false, 0, err
	}
	cells := inkCells(img, dpi)
	return cells <= maxCells, cells, nil
}

// innerRect ist die Seite ohne den Rand, der nicht bewertet wird.
func innerRect(b image.Rectangle) image.Rectangle {
	mx, my := b.Dx()*blankMarginPerc/100, b.Dy()*blankMarginPerc/100
	return image.Rect(b.Min.X+mx, b.Min.Y+my, b.Max.X-mx, b.Max.Y-my)
}

// grayAt liefert den Grauwert eines Pixels, schnell fuer Graustufenbilder.
func grayAt(img image.Image) func(x, y int) uint8 {
	if g, ok := img.(*image.Gray); ok {
		return func(x, y int) uint8 { return g.Pix[g.PixOffset(x, y)] }
	}
	return func(x, y int) uint8 { return color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y }
}

func inkCells(img image.Image, dpi int) int {
	r := innerRect(img.Bounds())
	gray := grayAt(img)

	cs := int(float64(dpi) * blankCellMM / 25.4)
	if cs < 4 {
		cs = 4
	}
	need := int(float64(cs*cs) * blankCellInk)
	cells := 0
	for cy := r.Min.Y; cy+cs <= r.Max.Y; cy += cs {
		for cx := r.Min.X; cx+cs <= r.Max.X; cx += cs {
			n := 0
			for y := cy; y < cy+cs && n < need; y++ {
				for x := cx; x < cx+cs; x++ {
					if gray(x, y) < blankDark {
						n++
					}
				}
			}
			if n >= need {
				cells++
			}
		}
	}
	return cells
}

// pageStats sammelt alle Kennzahlen einer Seite, fuer die Kalibrierung.
func pageStats(img image.Image, dpi int) PageStats {
	st := PageStats{InkCells: inkCells(img, dpi), MinGray: 255}
	r := innerRect(img.Bounds())
	gray := grayAt(img)
	var sum, dark, n int
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			v := gray(x, y)
			sum += int(v)
			if v < blankDark {
				dark++
			}
			if v < st.MinGray {
				st.MinGray = v
			}
			n++
		}
	}
	if n > 0 {
		st.MeanGray = float64(sum) / float64(n)
		st.DarkPerMil = 1000 * float64(dark) / float64(n)
	}
	return st
}

// dropBlank entfernt leere Seiten, behaelt aber mindestens eine.
func dropBlank(pages []string, dpi, maxCells int) (kept []string, removed int) {
	for _, p := range pages {
		if blank, _, err := isBlank(p, dpi, maxCells); err == nil && blank {
			removed++
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return pages, 0
	}
	return kept, removed
}

// splitSheets teilt einen Stapel an leeren Blaettern in einzelne Dokumente.
// Ein Blatt trennt, wenn alle seine Seiten leer sind; beim doppelseitigen
// Scan also Vorder- und Rueckseite. Trennblaetter fallen weg, ebenso leere
// Seiten in den Dokumenten (Rueckseiten einseitig bedruckter Blaetter);
// deren Zahl steht in dropped. Mehrere Trennblaetter hintereinander, eines
// ganz vorne oder ganz hinten ergeben kein leeres Dokument.
func splitSheets(sheets [][]string, blank func(string) bool) (docs [][]string, separators, dropped int) {
	var cur []string
	for _, sh := range sheets {
		var content []string
		for _, p := range sh {
			if !blank(p) {
				content = append(content, p)
			}
		}
		if len(content) == 0 {
			separators++
			if len(cur) > 0 {
				docs = append(docs, cur)
				cur = nil
			}
			continue
		}
		dropped += len(sh) - len(content)
		cur = append(cur, content...)
	}
	if len(cur) > 0 {
		docs = append(docs, cur)
	}
	return docs, separators, dropped
}
