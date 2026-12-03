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
	select {
	case s.flip <- a:
		s.job.Waiting = false
		return true
	default:
		return false
	}
}

// interleave setzt Vorder- und Rueckseiten zusammen. backs liegt in
// Scanreihenfolge vor, also umgekehrt. Stimmen die Anzahlen nicht ueberein
// (Doppeleinzug, Blatt vergessen), wird so weit wie moeglich verschraenkt
// und der Rest angehaengt; ok ist dann false.
func interleave(fronts, backs []string) (out []string, ok bool) {
	n := len(fronts)
	if len(backs) < n {
		n = len(backs)
	}
	for i := 0; i < n; i++ {
		out = append(out, fronts[i], backs[len(backs)-1-i])
	}
	out = append(out, fronts[n:]...)
	for i := len(backs) - 1 - n; i >= 0; i-- {
		out = append(out, backs[i])
	}
	return out, len(fronts) == len(backs)
}
