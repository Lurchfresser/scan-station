package main

import "time"

// Doppelseitiges Scannen mit einem Einzug, der nur eine Seite kann:
// Erst laufen alle Vorderseiten durch, dann dreht man den Stapel um und
// legt ihn erneut ein. Die Rueckseiten kommen dabei in umgekehrter
// Reihenfolge (die Rueckseite des letzten Blatts zuerst).

type duplexAction int

const (
	duplexContinue duplexAction = iota // Rueckseiten scannen
	duplexSkip                         // ohne Rueckseiten fertigstellen
	duplexAccept                       // Rueckseiten trotz falscher Anzahl nehmen
)

// So lange wartet der Auftrag auf das Umdrehen, danach wird er mit den
// Vorderseiten abgeschlossen, damit das Geraet nicht ewig blockiert ist.
const duplexWait = 30 * time.Minute

// DuplexAction meldet dem wartenden Auftrag, wie es weitergeht. Nur die
// Person, der der Auftrag gehoert, darf das.
func (s *Station) DuplexAction(userID string, a duplexAction) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy || s.job == nil || s.job.UserID != userID || !s.job.Waiting || s.flip == nil {
		return false
	}
	if a == duplexAccept && !s.job.CanAccept {
		return false
	}
	select {
	case s.flip <- a:
		s.job.Waiting = false
		return true
	default:
		return false
	}
}

// pairSheets ordnet Vorder- und Rueckseiten den Blaettern zu: ein Eintrag
// pro Blatt, erst die Vorder-, dann die Rueckseite. backs liegt in
// Scanreihenfolge vor, also umgekehrt. Stimmen die Anzahlen nicht ueberein
// (Doppeleinzug, Blatt vergessen), wird so weit wie moeglich gepaart und der
// Rest als einzelne Seiten angehaengt; ok ist dann false.
func pairSheets(fronts, backs []string) (sheets [][]string, ok bool) {
	n := min(len(fronts), len(backs))
	for i := 0; i < n; i++ {
		sheets = append(sheets, []string{fronts[i], backs[len(backs)-1-i]})
	}
	for _, f := range fronts[n:] {
		sheets = append(sheets, []string{f})
	}
	for i := len(backs) - 1 - n; i >= 0; i-- {
		sheets = append(sheets, []string{backs[i]})
	}
	return sheets, len(fronts) == len(backs)
}

// singleSheets macht aus einseitig gescannten Seiten je ein Blatt.
func singleSheets(pages []string) [][]string {
	sheets := make([][]string, len(pages))
	for i, p := range pages {
		sheets[i] = []string{p}
	}
	return sheets
}

// flatten reiht die Seiten aller Blaetter aneinander.
func flatten(sheets [][]string) []string {
	var out []string
	for _, sh := range sheets {
		out = append(out, sh...)
	}
	return out
}
