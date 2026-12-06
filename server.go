package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cookieName     = "scanstation"
	sessionTTL     = 12 * time.Hour
	maxLoginTries  = 6
	loginLockout   = 10 * time.Minute
	cleanupSession = time.Hour
)

type session struct {
	userID  string
	expires time.Time
}

type loginAttempt struct {
	count int
	until time.Time
}

type Server struct {
	cfg Config
	st  *Station

	mu       sync.Mutex
	sessions map[string]session
	attempts map[string]*loginAttempt
}

func NewServer(cfg Config, st *Station) *Server {
	s := &Server{
		cfg:      cfg,
		st:       st,
		sessions: map[string]session{},
		attempts: map[string]*loginAttempt{},
	}
	go s.sessionJanitor()
	return s
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/login", s.handleLogin)
	mux.HandleFunc("/logout", s.handleLogout)
	mux.HandleFunc("/scan", s.handleScan)
	mux.HandleFunc("/cancel", s.handleCancel)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/download/", s.handleDownload)
	mux.HandleFunc("/delete", s.handleDelete)
	mux.HandleFunc("/preview/", s.handlePreview)
	mux.HandleFunc("/duplex", s.handleDuplex)
	mux.HandleFunc("/confirm", s.handleConfirm)
	mux.HandleFunc("/favicon.svg", handleIcon(faviconSVG, "image/svg+xml"))
	// Manche Browser fragen ohne Hinweis im HTML nach /favicon.ico; PNG
	// unter diesem Namen verstehen alle.
	mux.HandleFunc("/favicon.ico", handleIcon(faviconPNG32, "image/png"))
	mux.HandleFunc("/apple-touch-icon.png", handleIcon(touchIconPNG, "image/png"))
	return mux
}

// ---------------------------------------------------------------- Sitzungen

func (s *Server) sessionJanitor() {
	for {
		time.Sleep(cleanupSession)
		now := time.Now()
		s.mu.Lock()
		for tok, sess := range s.sessions {
			if now.After(sess.expires) {
				delete(s.sessions, tok)
			}
		}
		for ip, a := range s.attempts {
			if now.After(a.until) {
				delete(s.attempts, ip)
			}
		}
		s.mu.Unlock()
	}
}

func (s *Server) currentUser(r *http.Request) (User, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return User{}, false
	}

	s.mu.Lock()
	sess, ok := s.sessions[c.Value]
	if ok && time.Now().After(sess.expires) {
		delete(s.sessions, c.Value)
		ok = false
	}
	s.mu.Unlock()

	if !ok {
		return User{}, false
	}
	return s.cfg.userByID(sess.userID)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		// Traefik haengt die Adresse, von der es die Anfrage bekam, hinten an.
		// Nur dieser Eintrag ist vertrauenswuerdig, davor kann der Client
		// beliebiges eintragen.
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// checkLockout meldet, ob von dieser Adresse gerade Anmeldeversuche
// gesperrt sind, und wie lange noch.
func (s *Server) checkLockout(ip string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[ip]
	if !ok {
		return false, 0
	}
	if a.count >= maxLoginTries && time.Now().Before(a.until) {
		return true, time.Until(a.until).Round(time.Second)
	}
	if time.Now().After(a.until) {
		delete(s.attempts, ip)
	}
	return false, 0
}

func (s *Server) noteFailedLogin(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[ip]
	if !ok {
		a = &loginAttempt{}
		s.attempts[ip] = a
	}
	a.count++
	a.until = time.Now().Add(loginLockout)
}

func (s *Server) clearFailedLogins(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attempts, ip)
}

// ---------------------------------------------------------------- Handler

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	u, ok := s.currentUser(r)
	if !ok {
		s.renderLogin(w, r, "")
		return
	}
	s.renderMain(w, r, u, r.URL.Query().Get("err"), r.URL.Query().Get("info"))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	ip := s.clientIP(r)
	if locked, wait := s.checkLockout(ip); locked {
		s.renderLogin(w, r, fmt.Sprintf("Zu viele Fehlversuche. Bitte in %s erneut probieren.", wait))
		return
	}

	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, "Die Eingabe konnte nicht gelesen werden.")
		return
	}

	id := r.FormValue("user")
	pin := r.FormValue("pin")

	u, found := s.cfg.userByID(id)
	// Der PIN-Vergleich laeuft in konstanter Zeit, und bei unbekanntem
	// Benutzer wird gegen einen Platzhalter verglichen, damit die Antwortzeit
	// nichts verraet.
	expected := "kein-benutzer-vorhanden"
	if found {
		expected = u.PIN
	}
	okPIN := subtle.ConstantTimeCompare([]byte(pin), []byte(expected)) == 1

	if !found || !okPIN {
		s.noteFailedLogin(ip)
		log.Printf("Fehlgeschlagene Anmeldung von %s (Benutzer %q)", ip, id)
		s.renderLogin(w, r, "Name oder PIN stimmt nicht.")
		return
	}

	s.clearFailedLogins(ip)

	tok := newToken(24)
	s.mu.Lock()
	s.sessions[tok] = session{userID: u.ID, expires: time.Now().Add(sessionTTL)}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isHTTPS(r),
		MaxAge:   int(sessionTTL.Seconds()),
	})
	next := safeNext(r.FormValue("next"))
	if next == "" {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// safeNext laesst als Ziel nach der Anmeldung nur Downloads auf dieser
// Seite zu, damit der Parameter nicht auf fremde Seiten umleitet.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/download/") || strings.ContainsAny(next, "\\\r\n") {
		return ""
	}
	return next
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectErr(w, r, "Die Eingabe konnte nicht gelesen werden.")
		return
	}

	mode, ok := allowedModes[r.FormValue("mode")]
	if !ok {
		mode = allowedModes["gray"]
	}

	res, err := strconv.Atoi(r.FormValue("resolution"))
	if err != nil || !allowedResolutions[res] {
		res = defaultResolution
	}

	source := sourceADF
	duplex, batch := false, false
	switch r.FormValue("source") {
	case "flatbed":
		source = sourceFlatbed
	case "adf_duplex":
		duplex = true
	case "adf_batch":
		batch = true
	case "adf_batch_duplex":
		// Die Vorderseiten legen die Reihenfolge der Blaetter fest, die
		// Rueckseiten werden zugeordnet. Ein beidseitig leeres Blatt trennt.
		batch, duplex = true, true
	}

	expected := 0
	if v := strings.TrimSpace(r.FormValue("expected")); v != "" && source == sourceADF {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxExpected {
			redirectErr(w, r, fmt.Sprintf("Die Anzahl der Blätter muss eine Zahl von 1 bis %d sein.", maxExpected))
			return
		}
		expected = n
	}

	var names []string
	if batch {
		names = splitNames(r.FormValue("names"))
		if len(names) > maxBatchNames {
			redirectErr(w, r, fmt.Sprintf("Höchstens %d Namen auf einmal.", maxBatchNames))
			return
		}
	} else if p := strings.TrimSpace(r.FormValue("prefix")); p != "" {
		names = []string{cleanName(p)}
	}
	if len(names) == 0 {
		names = []string{"scan"}
	}
	for _, n := range names {
		// cleanName liefert nur erlaubte Zeichen; das hier ist die letzte
		// Sicherung, bevor ein Name in einen Dateinamen geht.
		if !validPrefix.MatchString(n) {
			redirectErr(w, r, fmt.Sprintf("Der Name „%s“ ist als Dateiname nicht möglich.", n))
			return
		}
	}

	output := outputPDF
	if r.FormValue("output") == outputPNG {
		output = outputPNG
	}

	opts := ScanOptions{
		Mode: mode, Resolution: res, Source: source, Names: names, Output: output,
		Duplex:    duplex,
		Batch:     batch,
		Expected:  expected,
		OCR:       r.FormValue("ocr") == "1",
		DropBlank: r.FormValue("drop_blank") == "1",
	}
	if err := s.st.Start(u, opts); err != nil {
		redirectErr(w, r, "Es läuft gerade ein anderer Scan. Bitte warten, das Gerät kann nur einen Auftrag auf einmal.")
		return
	}
	log.Printf("Auftrag gestartet von %s: %s, %d dpi, %s, doppelseitig=%v, Stapel=%v, Blätter=%d, %s, OCR=%v, Leerseiten weg=%v, Namen=%v",
		u.ID, mode, res, source, duplex, batch, expected, output, opts.OCR, opts.DropBlank, names)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok || r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	job := s.st.Snapshot()
	// Nur der eigene Auftrag darf abgebrochen werden.
	if job.State == StateRunning && job.UserID != u.ID {
		redirectErr(w, r, "Dieser Scan gehört jemand anderem.")
		return
	}
	s.st.Cancel()
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

type statusResponse struct {
	State    JobState `json:"state"`
	Step     string   `json:"step"`
	Progress int      `json:"progress"`
	Pages    int      `json:"pages"`
	Note     string   `json:"note"`
	File     string   `json:"file"`
	Mine     bool     `json:"mine"`
	Who      string   `json:"who"`
	Elapsed  int      `json:"elapsed"`
	Job      string   `json:"job,omitempty"`
	Done     int      `json:"done"`
	Waiting  bool     `json:"waiting"`
	Fronts   int      `json:"fronts"`
	Warn     string   `json:"warn"`
	Confirm  bool     `json:"confirm"`
	Problem  string   `json:"flip_problem"`
	Accept   bool     `json:"can_accept"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		http.Error(w, "nicht angemeldet", http.StatusUnauthorized)
		return
	}

	job := s.st.Snapshot()
	resp := statusResponse{
		State:    job.State,
		Step:     job.Step,
		Progress: job.Progress,
		Pages:    job.Pages,
		Mine:     job.UserID == u.ID,
		Who:      job.UserName,
	}
	if resp.Mine {
		resp.Note = job.Note
		resp.File = job.File
		resp.Job = job.ID
		resp.Waiting = job.Waiting
		resp.Fronts = job.Fronts
		resp.Warn = job.CountWarn
		resp.Confirm = job.Confirm
		resp.Problem = job.FlipProblem
		resp.Accept = job.CanAccept
		if job.State == StateRunning {
			resp.Done = s.st.CompletedPages(u.ID)
		}
	}
	if !job.Started.IsZero() {
		end := job.Finished
		if job.State == StateRunning {
			end = time.Now()
		}
		resp.Elapsed = int(end.Sub(job.Started).Seconds())
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		// Link aus Matrix ohne Anmeldung: nach dem Login hierher zurueck.
		http.Redirect(w, r, "/?next="+urlEncode(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}

	name := strings.TrimPrefix(r.URL.Path, "/download/")
	path, err := s.st.filePath(u.ID, name)
	if err != nil {
		http.Error(w, "ungültiger Dateiname", http.StatusBadRequest)
		return
	}

	if strings.HasSuffix(name, ".png") {
		w.Header().Set("Content-Type", "image/png")
	} else {
		w.Header().Set("Content-Type", "application/pdf")
	}
	// ?view=1 zeigt die Datei im Browser an (Links aus Matrix), sonst
	// wird sie heruntergeladen.
	disp := "attachment"
	if r.URL.Query().Get("view") == "1" {
		disp = "inline"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disp, name))
	http.ServeFile(w, r, path)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok || r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectErr(w, r, "Die Eingabe konnte nicht gelesen werden.")
		return
	}

	name := r.FormValue("name")
	if err := s.st.deleteFile(u.ID, name); err != nil {
		redirectErr(w, r, "Die Datei konnte nicht gelöscht werden.")
		return
	}
	http.Redirect(w, r, "/?info="+urlEncode("Datei gelöscht."), http.StatusSeeOther)
}

// handleConfirm beantwortet, ob ein auffaelliger Scan trotzdem an
// Paperless geht: action=send oder action=keep.
func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok || r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.st.ConfirmUpload(u.ID, r.FormValue("action") == "send") {
		redirectErr(w, r, "Es wartet gerade kein eigener Scan auf eine Entscheidung.")
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleDuplex setzt einen wartenden Doppelseitig-Auftrag fort:
// action=continue scannt die Rueckseiten, action=skip schliesst ohne ab.
func (s *Server) handleDuplex(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok || r.Method != http.MethodPost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	a := duplexContinue
	switch r.FormValue("action") {
	case "skip":
		a = duplexSkip
	case "accept":
		a = duplexAccept
	}
	if !s.st.DuplexAction(u.ID, a) {
		redirectErr(w, r, "Es wartet gerade kein eigener Scan auf die Rückseiten.")
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handlePreview liefert eine verkleinerte Ansicht einer bereits gescannten
// Seite des eigenen, laufenden Auftrags: GET /preview/<seite>
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		http.Error(w, "nicht angemeldet", http.StatusUnauthorized)
		return
	}
	n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/preview/"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	path, err := s.st.Preview(u.ID, n)
	if err != nil {
		if !errors.Is(err, errNoPreview) {
			log.Printf("Vorschau Seite %d: %v", n, err)
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	// Die URL enthaelt die Auftragsnummer, deshalb darf der Browser cachen.
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, path)
}

// isHTTPS meldet, ob der Browser die Seite per HTTPS sieht, direkt oder
// ueber den Proxy. Dann bekommt das Sitzungscookie das Secure-Flag.
func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return s.cfg.TrustProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

const maxBatchNames = 100

// Mehr Blaetter fasst kein Einzug; schuetzt nur vor Unsinn im Formular.
const maxExpected = 1000

// splitNames liest die Namen fuer den Stapelbetrieb: einer pro Zeile oder
// durch Komma bzw. Semikolon getrennt. Leere Eintraege fallen weg; jeder
// Name wird mit cleanName zu einem gueltigen Dateinamen.
func splitNames(s string) []string {
	var out []string
	for _, n := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' }) {
		if strings.TrimSpace(n) != "" {
			out = append(out, cleanName(n))
		}
	}
	return out
}

var umlauts = strings.NewReplacer(
	"ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue", "ß", "ss",
	"á", "a", "à", "a", "â", "a", "é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "ó", "o", "ò", "o", "ô", "o",
	"ú", "u", "ù", "u", "û", "u", "ç", "c", "ñ", "n",
)

// cleanName macht aus einer Eingabe einen Namen, der in Dateinamen erlaubt
// ist, statt sie abzulehnen: Umlaute werden ausgeschrieben (ä -> ae),
// Leerzeichen und alle anderen Zeichen zu "_", hoechstens 32 Zeichen. Bleibt
// nichts uebrig, heisst das Dokument "scan"; so verrutscht im Stapelbetrieb
// die Reihenfolge der Namen nicht.
func cleanName(s string) string {
	var b strings.Builder
	for _, r := range umlauts.Replace(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := b.String()
	for strings.Contains(name, "__") {
		name = strings.ReplaceAll(name, "__", "_")
	}
	name = strings.Trim(name, "_")
	if len(name) > 32 {
		name = strings.TrimRight(name[:32], "_")
	}
	if name == "" {
		return "scan"
	}
	return name
}

func redirectErr(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/?err="+urlEncode(msg), http.StatusSeeOther)
}
