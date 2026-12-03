package main

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kalibrierung der Leerseiten-Erkennung: Leere weisse Blaetter laufen in
// jeder Farbeinstellung und Aufloesung durch den Einzug, fuer jede Seite
// werden die Kennzahlen gemessen. Daraus ergibt sich, wie viele
// "beschriebene" Zellen eine leere Seite bei diesem Geraet hoechstens hat
// (Staub, Einzugsspuren, Rauschen), und damit SCAN_BLANK_MAX_CELLS.
//
// Aufruf, waehrend kein Scan laeuft:
//
//	scan-station calibrate                   alle Einstellungen der Weboberflaeche
//	scan-station calibrate -pages 5 -modes gray,bw -dpi 200,300
//
// Gemessen wird nur, was die Weboberflaeche anbietet (uiResolutions,
// allowedModes), denn nur damit wird gescannt.

type calibOptions struct {
	pages int
	modes []string // Schluessel aus allowedModes
	dpis  []int
	out   string
}

type calibRow struct {
	mode string
	dpi  int
	page int
	st   PageStats
}

func runCalibrate(args []string) error {
	fs := newFlagSet("calibrate")
	pages := fs.Int("pages", 3, "leere Blaetter je Kombination aus Farbe und Aufloesung")
	modes := fs.String("modes", "gray,color,bw", "Farbeinstellungen: gray, color, bw")
	dpis := fs.String("dpi", joinInts(uiDPIs()), "Aufloesungen, durch Komma getrennt")
	out := fs.String("out", "", "CSV-Datei fuer die Messwerte (Standard: im Datenordner)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Nur Scanner, Papierformat und Datenordner werden gebraucht, deshalb
	// keine volle Pruefung der Konfiguration (Benutzer usw.).
	cfg := defaultConfig()
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return err
	}

	opt := calibOptions{pages: *pages, out: *out}
	if opt.pages < 1 {
		return fmt.Errorf("-pages muss mindestens 1 sein")
	}
	for _, m := range strings.Split(*modes, ",") {
		m = strings.TrimSpace(m)
		if _, ok := allowedModes[m]; !ok {
			return fmt.Errorf("unbekannte Farbeinstellung %q (erlaubt: gray, color, bw)", m)
		}
		opt.modes = append(opt.modes, m)
	}
	for _, d := range strings.Split(*dpis, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(d))
		if err != nil || !allowedResolutions[n] {
			return fmt.Errorf("Aufloesung %q bietet die Weboberflaeche nicht an (verfuegbar: %s)", d, joinInts(uiDPIs()))
		}
		opt.dpis = append(opt.dpis, n)
	}
	if opt.out == "" {
		opt.out = filepath.Join(cfg.DataDir, "blank-calibration_"+time.Now().Format("2006-01-02_1504")+".csv")
	}

	total := opt.pages * len(opt.modes) * len(opt.dpis)
	fmt.Printf("Kalibrierung der Leerseiten-Erkennung\n")
	fmt.Printf("Scanner %s, %d Kombination(en) à %d Blatt = %d leere Blätter insgesamt.\n",
		cfg.Scanner, len(opt.modes)*len(opt.dpis), opt.pages, total)
	// Ohne Tastatur (etwa aus einem anderen Programm gestartet) geht es
	// sofort los, und bei leerem Einzug wird einfach wiederholt, bis wieder
	// Blaetter drin sind.
	in := bufio.NewReader(os.Stdin)
	interactive := true
	fmt.Printf("Leere weiße Blätter in den Einzug legen (so viele wie passen) und Enter drücken. ")
	switch waitEnter(in) {
	case enterQuit:
		return nil
	case enterNoInput:
		interactive = false
		fmt.Printf("\nOhne Tastatur: Es geht sofort los. Ist der Einzug leer, einfach die Blätter aus der "+
			"Ablage wieder einlegen; es wird alle %s neu versucht, bis zu %s lang.\n", calibRetry, calibGiveUp)
	}

	if err := os.MkdirAll(filepath.Dir(opt.out), 0o700); err != nil {
		return err
	}
	f, err := os.Create(opt.out)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"mode", "dpi", "page", "ink_cells", "dark_permil", "mean_gray", "min_gray"})

	tmp, err := os.MkdirTemp("", "scanstation-calib-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	var rows []calibRow
	fmt.Printf("\n%-6s %4s %5s  %9s %8s %9s %8s\n", "Farbe", "dpi", "Blatt", "Zellen", "dunkel‰", "Mittel", "Minimum")
	stopped := false
	var waitingSince time.Time // seit wann der Einzug leer ist (ohne Tastatur)
	for _, mode := range opt.modes {
		for _, dpi := range opt.dpis {
			got := 0
			for got < opt.pages && !stopped {
				files, msg := calibScan(cfg, tmp, mode, dpi, got+1, opt.pages-got)
				if len(files) == 0 {
					if interactive {
						fmt.Printf("Keine Seite gescannt (%s). Blätter aus der Ablage wieder in den Einzug legen, "+
							"Enter drücken (q beendet). ", msg)
						switch waitEnter(in) {
						case enterQuit:
							stopped = true
						case enterNoInput:
							interactive = false
						}
						continue
					}
					if waitingSince.IsZero() {
						waitingSince = time.Now()
						fmt.Printf("Keine Seite gescannt (%s). Warte auf Blätter im Einzug …\n", msg)
					}
					if time.Since(waitingSince) > calibGiveUp {
						fmt.Printf("Seit %s keine Blätter im Einzug, Abbruch.\n", calibGiveUp)
						stopped = true
						continue
					}
					time.Sleep(calibRetry)
					continue
				}
				waitingSince = time.Time{}
				for _, p := range files {
					got++
					img, err := loadPNG(p)
					os.Remove(p)
					if err != nil {
						fmt.Printf("  %s: %v\n", filepath.Base(p), err)
						continue
					}
					r := calibRow{mode: mode, dpi: dpi, page: got, st: pageStats(img, dpi)}
					rows = append(rows, r)
					fmt.Printf("%-6s %4d %5d  %9d %8.2f %9.1f %8d\n", mode, dpi, got,
						r.st.InkCells, r.st.DarkPerMil, r.st.MeanGray, r.st.MinGray)
					w.Write([]string{mode, strconv.Itoa(dpi), strconv.Itoa(got),
						strconv.Itoa(r.st.InkCells), fmt.Sprintf("%.3f", r.st.DarkPerMil),
						fmt.Sprintf("%.2f", r.st.MeanGray), strconv.Itoa(int(r.st.MinGray))})
					w.Flush()
				}
			}
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}

	printCalibSummary(rows, cfg.BlankMaxCells)
	fmt.Printf("\nMesswerte gespeichert: %s\n", opt.out)
	return nil
}

// uiDPIs sind die Aufloesungen der Weboberflaeche, aufsteigend.
func uiDPIs() []int {
	var d []int
	for _, r := range uiResolutions {
		d = append(d, r.DPI)
	}
	return d
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}

// calibScan scannt bis zu count Seiten aus dem Einzug nach dir. Zurueck
// kommen die fertigen Dateien und bei keiner Seite die Meldung des Scanners.
func calibScan(cfg Config, dir, mode string, dpi, start, count int) ([]string, string) {
	pattern := filepath.Join(dir, fmt.Sprintf("%s_%d_%%03d.png", mode, dpi))
	cmd := exec.Command("scanimage",
		"-d", cfg.Scanner,
		"--source", sourceADF,
		"--mode", allowedModes[mode],
		"--resolution", strconv.Itoa(dpi),
		"-l", "0", "-t", "0",
		"-x", strconv.Itoa(cfg.PaperWidthMM),
		"-y", strconv.Itoa(cfg.PaperHeightMM),
		"--format=png",
		"--batch="+pattern,
		fmt.Sprintf("--batch-start=%d", start),
		fmt.Sprintf("--batch-count=%d", count),
	)
	fmt.Printf("… %s, %d dpi, %d Blatt\r", mode, dpi, count)
	out, err := cmd.CombinedOutput()

	var files []string
	for i := start; i < start+count; i++ {
		p := fmt.Sprintf(pattern, i)
		if st, e := os.Stat(p); e == nil && st.Size() > 0 {
			files = append(files, p)
		} else {
			os.Remove(p)
		}
	}
	if len(files) > 0 {
		return files, ""
	}
	return nil, explainScanError(strings.TrimSpace(string(out)), err)
}

func printCalibSummary(rows []calibRow, current int) {
	if len(rows) == 0 {
		fmt.Println("\nKeine Messwerte.")
		return
	}
	type key struct {
		mode string
		dpi  int
	}
	worst := map[key]PageStats{}
	var keys []key
	maxCells := 0
	for _, r := range rows {
		k := key{r.mode, r.dpi}
		w, ok := worst[k]
		if !ok {
			keys = append(keys, k)
			w = r.st
		}
		w.InkCells = max(w.InkCells, r.st.InkCells)
		w.DarkPerMil = max(w.DarkPerMil, r.st.DarkPerMil)
		w.MeanGray = min(w.MeanGray, r.st.MeanGray)
		w.MinGray = min(w.MinGray, r.st.MinGray)
		worst[k] = w
		maxCells = max(maxCells, r.st.InkCells)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].mode != keys[j].mode {
			return keys[i].mode < keys[j].mode
		}
		return keys[i].dpi < keys[j].dpi
	})

	fmt.Printf("\nUngünstigster Wert je Einstellung (leere Seite gilt als leer bis %d Zellen):\n", current)
	fmt.Printf("%-6s %4s  %9s %8s %9s  %s\n", "Farbe", "dpi", "Zellen", "dunkel‰", "Mittel", "")
	for _, k := range keys {
		w := worst[k]
		verdict := "erkannt"
		if w.InkCells > current {
			verdict = "NICHT als leer erkannt"
		}
		fmt.Printf("%-6s %4d  %9d %8.2f %9.1f  %s\n", k.mode, k.dpi, w.InkCells, w.DarkPerMil, w.MeanGray, verdict)
	}

	// Etwas Luft ueber dem schlechtesten Messwert, denn einzelne Blaetter
	// sind staubiger als andere. Eine Zeile Text belegt schon um die 50
	// Zellen, ein einzelnes Wort etwa 5 bis 15.
	rec := max(defaultBlankMaxCells, maxCells+max(2, maxCells/2))
	fmt.Printf("\nHöchstens %d beschriebene Zellen auf einer leeren Seite gemessen.\n", maxCells)
	switch {
	case maxCells <= current:
		fmt.Printf("Die aktuelle Grenze SCAN_BLANK_MAX_CELLS=%d reicht. Mit etwas Reserve: SCAN_BLANK_MAX_CELLS=%d\n",
			current, max(current, rec))
	default:
		fmt.Printf("Empfehlung: SCAN_BLANK_MAX_CELLS=%d (aktuell %d)\n", rec, current)
	}
	if rec > 20 {
		fmt.Println("Achtung: Bei so hohen Werten können fast leere Seiten mit nur einem Wort oder einer " +
			"Unterschrift als leer gelten. Schmutziges Glas im Einzug reinigen oder die betroffene " +
			"Einstellung (siehe Tabelle) für den Stapelbetrieb meiden.")
	}
}

// Ohne Tastatur: so oft und so lange wird bei leerem Einzug neu versucht.
const (
	calibRetry  = 15 * time.Second
	calibGiveUp = 20 * time.Minute
)

type enterResult int

const (
	enterOK      enterResult = iota // Enter gedrueckt
	enterQuit                       // "q" eingegeben
	enterNoInput                    // keine Eingabe moeglich (Eingabe geschlossen)
)

// waitEnter wartet auf Enter.
func waitEnter(in *bufio.Reader) enterResult {
	line, err := in.ReadString('\n')
	if err != nil {
		return enterNoInput
	}
	if strings.EqualFold(strings.TrimSpace(line), "q") {
		return enterQuit
	}
	return enterOK
}
