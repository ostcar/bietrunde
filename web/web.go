package web

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	tt "text/template"

	"github.com/gorilla/mux"
	"github.com/ostcar/bietrunde/config"
	"github.com/ostcar/bietrunde/mail"
	"github.com/ostcar/bietrunde/model"
	"github.com/ostcar/bietrunde/user"
	"github.com/ostcar/bietrunde/web/template"
	"github.com/ostcar/sticky"
	"github.com/starfederation/datastar-go/datastar"
	"golang.org/x/exp/slog"
)

const cookieName = "bietrunde"

//go:embed files
var publicFiles embed.FS

//go:generate templ generate -path template

// Run starts the server.
func Run(ctx context.Context, s *sticky.Sticky[model.Model], cfg config.Config) error {
	handler := newServer(cfg, s)

	httpSRV := &http.Server{
		Addr:        cfg.WebListenAddr,
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	// Shutdown logic in separate goroutine.
	wait := make(chan error)
	go func() {
		// Wait for the context to be closed.
		<-ctx.Done()

		if err := httpSRV.Shutdown(context.WithoutCancel(ctx)); err != nil {
			wait <- fmt.Errorf("HTTP server shutdown: %w", err)
			return
		}
		wait <- nil
	}()

	fmt.Printf("Listen webserver on: %s\n", cfg.WebListenAddr)
	if err := httpSRV.ListenAndServe(); err != http.ErrServerClosed {
		return fmt.Errorf("HTTP Server failed: %v", err)
	}

	return <-wait
}

type server struct {
	http.Handler
	cfg   config.Config
	model *sticky.Sticky[model.Model]
}

func newServer(cfg config.Config, s *sticky.Sticky[model.Model]) server {
	srv := server{
		cfg:   cfg,
		model: s,
	}
	srv.registerHandlers()

	return srv
}

func (s *server) registerHandlers() {
	router := mux.NewRouter()

	router.PathPrefix("/assets").Handler(handleStatic())
	router.Handle("/logout", handleError(s.handleLogout))

	router.Handle("/", handleError(s.handleHome))
	router.Handle("/edit", handleError(s.handleEdit))
	router.Handle("/vertrag", handleError(s.handleVertrag))
	router.Handle("/sse", handleError(s.handleSSE))

	router.Handle("/admin", handleError(s.adminPage(s.handleAdmin)))
	router.Handle("/admin/new", handleError(s.adminPage(s.handleAdminNew)))
	router.Handle("/admin/edit/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminEdit)))
	router.Handle("/admin/delete/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminDelete)))
	router.Handle("/admin/anwesend/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminAnwesend)))
	router.Handle("/admin/abwesend/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminAbwesend)))
	router.Handle("/admin/can_self_edit/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminSetCanSelfEdit)))
	router.Handle("/admin/can_not_self_edit/{id:[0-9]+}", handleError(s.adminPage(s.handleAdminSetCanNotSelfEdit)))
	router.Handle("/admin/state", handleError(s.adminPage(s.handleAdminState)))
	router.Handle("/admin/reset-gebot", handleError(s.adminPage(s.handleAdminResetGebot)))
	router.Handle("/admin/zip", handleError(s.adminPage(s.handleAdminZIP)))
	router.Handle("/admin/verteilstellen", handleError(s.adminPage(s.handleVerteilstellen)))
	router.Handle("/admin/send_confirmation", handleError(s.adminPage(s.handleAdminSendConfirmation)))
	router.Handle("/admin/sse", handleError(s.adminPage(s.handleAdminSSE)))

	s.Handler = loggingMiddleware(router)
}

func (s server) handleLogout(w http.ResponseWriter, r *http.Request) error {
	user.Logout(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s server) handleHome(w http.ResponseWriter, r *http.Request) error {
	u, _ := user.FromRequest(r, []byte(s.cfg.Secret))
	if bietID := r.URL.Query().Get("biet-id"); bietID != "" {
		m, done := s.model.ForReading()
		defer done()
		state := m.State
		id, _ := strconv.Atoi(bietID)
		u.BieterID = id
		_, ok := m.Bieter[u.BieterID]
		if u.IsAnonymous() || !ok {
			return s.showLoginPage(r.Context(), w, state, "", "")
		}

		u.SetCookie(w, []byte(s.cfg.Secret))
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}

	m, done := s.model.ForReading()

	bieter, ok := m.Bieter[u.BieterID]
	if u.IsAnonymous() || !ok {
		done()
		return s.handleLoginPage(w, r)
	}

	state := m.State
	done()
	return s.handleBieterDetail(w, r, state, bieter)
}

func (s server) handleLoginPage(w http.ResponseWriter, r *http.Request) error {
	m, done := s.model.ForReading()
	state := m.State
	done()

	switch r.Method {
	case http.MethodGet:

		return s.showLoginPage(r.Context(), w, state, "", "")

	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			return s.showLoginPage(r.Context(), w, state, "Formular kann nicht gelesen werden. Bitte versuche es erneut.", "Formular kann nicht gelesen werden. Bitte versuche es erneut.")
		}

		switch r.Form.Get("form") {
		case "login":
			return s.handleLoginPost(w, r)

		case "register":
			return s.handleRegisterPost(w, r)

		default:
			return s.showLoginPage(r.Context(), w, state, "Formular kann nicht gelesen werden. Bitte versuche es erneut.", "Formular kann nicht gelesen werden. Bitte versuche es erneut.")
		}

	default:
		http.Error(w, "Fehler", http.StatusMethodNotAllowed)
		return nil
	}
}

func (s server) showLoginPage(ctx context.Context, w http.ResponseWriter, state model.ServiceState, loginFormError, registerFormError string) error {
	return template.LoginPage(state, "", loginFormError, registerFormError).Render(ctx, w)
}

func (s server) handleLoginPost(w http.ResponseWriter, r *http.Request) error {
	m, done := s.model.ForReading()
	defer done()

	bieterID, _ := strconv.Atoi(r.Form.Get("bietnumber"))
	_, ok := m.Bieter[bieterID]
	state := m.State
	if !ok {
		return template.LoginPage(state, r.Form.Get("bietnumber"), "Bietnummer nicht bekannt. ", "").Render(r.Context(), w)
	}

	user := user.FromID(bieterID)
	user.SetCookie(w, []byte(s.cfg.Secret))
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s server) handleRegisterPost(w http.ResponseWriter, r *http.Request) error {
	m, write, done := s.model.ForWriting()
	defer done()

	state := m.State
	if state != model.StateRegistration {
		return template.LoginPage(m.State, "", "", "Registrierung nicht möglich").Render(r.Context(), w)
	}

	bieterID, event := m.BieterCreate()
	if err := write(event); err != nil {
		return template.LoginPage(m.State, "", "", userError(err)).Render(r.Context(), w)
	}

	user := user.FromID(bieterID)
	user.SetCookie(w, []byte(s.cfg.Secret))
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s server) handleBieterDetail(w http.ResponseWriter, r *http.Request, state model.ServiceState, bieter model.Bieter) error {
	invalidFields := bieter.InvalidFields()
	switch r.Method {
	case http.MethodGet:
		return template.Bieter(state, bieter, "", invalidFields).Render(r.Context(), w)

	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			return template.Bieter(state, bieter, "Formular kann nicht gelesen werden. Bitte versuche es erneut.", invalidFields).Render(r.Context(), w)
		}

		if r.Form.Get("form") != "gebot" {
			return template.Bieter(state, bieter, "", invalidFields).Render(r.Context(), w)
		}

		if state != model.StateOffer {
			return template.Bieter(state, bieter, "Aktuell kann kein Gebot abgegeben werden.", invalidFields).Render(r.Context(), w)
		}

		if !bieter.Anwesend {
			return template.Bieter(state, bieter, "Du musst anwesend sein um ein Gebot abzugeben.", invalidFields).Render(r.Context(), w)
		}

		gebot, err := model.GebotFromString(r.Form.Get("gebot"))
		if err != nil {
			return template.Bieter(state, bieter, "Dein Gebot muss eine Zahl sein.", invalidFields).Render(r.Context(), w)
		}

		m, write, done := s.model.ForWriting()
		defer done()

		if err := write(m.SetGebot(bieter.ID, gebot)); err != nil {
			return template.Bieter(state, bieter, userError(err), invalidFields).Render(r.Context(), w)
		}

		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil

	default:
		http.Error(w, "Fehler", http.StatusMethodNotAllowed)
		return nil

	}
}

func canEdit(state model.ServiceState, bieter model.Bieter) bool {
	return state == model.StateRegistration || (state == model.StateValidation && bieter.CanSelfEdit)
}

func (s server) handleEdit(w http.ResponseWriter, r *http.Request) error {
	user, err := user.FromRequest(r, []byte(s.cfg.Secret))
	if err != nil || user.BieterID == 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}

	switch r.Method {
	case http.MethodGet:
		m, done := s.model.ForReading()
		defer done()

		bieter, ok := m.Bieter[user.BieterID]

		if user.IsAnonymous() || !ok {
			return template.LoginPage(m.State, "", "", "").Render(r.Context(), w)
		}

		if !canEdit(m.State, bieter) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return nil
		}

		return template.BieterEdit(bieter, bieter.InvalidFields()).Render(r.Context(), w)

	case http.MethodPost:
		m, write, done := s.model.ForWriting()
		defer done()

		bieter, ok := m.Bieter[user.BieterID]
		if !ok {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return nil
		}

		if !canEdit(m.State, bieter) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return nil
		}

		bieter, errMsg := parseBieterEdit(r, bieter)
		if errMsg != "" {
			invalidFields := bieter.InvalidFields()
			invalidFields["form"] = errMsg
			return template.BieterEdit(bieter, invalidFields).Render(r.Context(), w)
		}

		if err := write(m.BieterUpdate(bieter)); err != nil {
			invalidFields := bieter.InvalidFields()
			invalidFields["form"] = userError(err)
			return template.BieterEdit(bieter, invalidFields).Render(r.Context(), w)
		}

		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil

	default:
		http.Error(w, "Fehler", http.StatusMethodNotAllowed)
		return nil
	}
}

func (s server) handleVertrag(w http.ResponseWriter, r *http.Request) error {
	user, err := user.FromRequest(r, []byte(s.cfg.Secret))
	if err != nil || user.BieterID == 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}

	if r.Method == http.MethodPost {
		m, write, done := s.model.ForWriting()
		defer done()

		event := m.BieterAcceptContract(user.BieterID)

		if err := write(event); err != nil {
			return fmt.Errorf("write accept contract event: %w", err)
		}

		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}

	m, done := s.model.ForReading()
	defer done()

	bieter, ok := m.Bieter[user.BieterID]
	if user.IsAnonymous() || !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}

	return template.Contract(addHTMLParagraphes(contract), bieter.ContractAccepted).Render(r.Context(), w)
}

func addHTMLParagraphes(text string) string {
	parts := strings.Split(text, "\n\n")
	b := new(strings.Builder)
	for _, part := range parts {
		fmt.Fprintf(b, "<p>%s</p>\n", part)
	}
	return b.String()
}

func (s server) handleSSE(w http.ResponseWriter, r *http.Request) error {
	w.Header().Add("Content-Type", "text/event-stream")
	w.Header().Add("Content-Disposition", "inline")

	u, err := user.FromRequest(r, []byte(s.cfg.Secret))
	if err != nil {
		return fmt.Errorf("get user from request: %w", err)
	}

	if u.IsAnonymous() {
		http.Error(w, "Only for logged in", 403)
		return nil
	}

	if ok := s.sendGebotShow(r.Context(), w, u.BieterID); !ok {
		return nil
	}

	for events := range s.model.Listen(r.Context()) {
		// TODO: If a user uses more then one tab, then set-state is not enough.
		if slices.Contains(events, "set-state") {
			if !s.sendGebotShow(r.Context(), w, u.BieterID) {
				break
			}
		}
	}

	return nil
}

func (s server) sendGebotShow(ctx context.Context, w http.ResponseWriter, bietID int) bool {
	// TODO: It would be much faster, if one routine woud handle all
	// connections, instead reading the db for each user at a time.
	m, done := s.model.ForReading()
	defer done()
	state := m.State
	bieter, ok := m.Bieter[bietID]
	if !ok {
		return false
	}

	w.Write([]byte("event: datastar-patch-elements\n"))
	// Go Templ parses the template in one line. It does not include \n. So one
	// `data: ` is enough.
	w.Write([]byte("data: elements "))
	if err := template.GebotShow(state, bieter, "").Render(ctx, w); err != nil {
		return false
	}
	w.Write([]byte("\n\n"))
	w.(http.Flusher).Flush()
	return true
}

func parseBieterEdit(r *http.Request, bieter model.Bieter) (model.Bieter, string) {
	if err := r.ParseForm(); err != nil {
		return bieter, "Formular kann nicht gelesen werden. Versuche es erneut"
	}

	bieter.Vorname = strings.TrimSpace(r.Form.Get("vorname"))
	bieter.Nachname = strings.TrimSpace(r.Form.Get("nachname"))
	bieter.Mail = strings.TrimSpace(r.Form.Get("mail"))
	bieter.Adresse = strings.TrimSpace(r.Form.Get("adresse"))
	bieter.Telefon = strings.TrimSpace(r.Form.Get("telefon"))
	bieter.Mitglied = r.Form.Has("mitglied")
	bieter.Verteilstelle = model.VerteilstelleFromAttr(strings.TrimSpace(r.Form.Get("verteilstelle")))
	bieter.GanzOderHalb = model.GanzOderHalbFromAttr(strings.TrimSpace(r.Form.Get("ganzOderHalb")))
	bieter.Teilpartner = strings.TrimSpace(r.Form.Get("teilpartner"))
	bieter.IBAN = strings.TrimSpace(r.Form.Get("iban"))
	bieter.Kontoinhaber = strings.TrimSpace(r.Form.Get("kontoinhaber"))
	bieter.Jaehrlich = strings.TrimSpace(r.Form.Get("abbuchung")) == "jaehrlich"
	return bieter, ""
}

func (s server) adminPage(next func(w http.ResponseWriter, r *http.Request) error) func(w http.ResponseWriter, r *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		user, err := user.FromRequest(r, []byte(s.cfg.Secret))
		if err == nil && user.IsAdmin {
			return next(w, r)
		}

		switch r.Method {
		case http.MethodGet:
			return template.AdminLogin("").Render(r.Context(), w)

		case http.MethodPost:
			if err := r.ParseForm(); err != nil {
				return template.AdminLogin("Formular kann nicht gelesen werden. Bitte versuche es erneut.").Render(r.Context(), w)
			}

			pw := r.Form.Get("password")
			if pw != s.cfg.AdminToken {
				return template.AdminLogin("Password ist falsch.").Render(r.Context(), w)
			}

			user.IsAdmin = true
			user.SetCookie(w, []byte(s.cfg.Secret))

			http.Redirect(w, r, "/admin", http.StatusSeeOther)

			return nil

		default:
			http.Error(w, "Fehler", http.StatusMethodNotAllowed)
			return nil
		}
	}
}

func getSort(r *http.Request) string {
	var input struct {
		Sort string `json:"sort"`
	}
	if err := datastar.ReadSignals(r, &input); err != nil {
		return ""
	}
	return input.Sort
}

func (s server) handleAdmin(w http.ResponseWriter, r *http.Request) error {
	m, done := s.model.ForReading()
	defer done()

	bieter := adminBieterList(m)

	sort := getSort(r)

	if r.Header.Get("Datastar-Request") == "true" {
		eTag := bieterETagValue(bieter, sort)
		w.Header().Add("ETag", eTag)

		if r.Header.Get("If-None-Match") == eTag {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}

		return template.AdminUserTable(bieter, sort).Render(r.Context(), w)
	}
	return template.Admin(m.State, bieter, sort).Render(r.Context(), w)
}

func bieterETagValue(bieter []model.Bieter, sort string) string {
	h := crc32.NewIEEE()
	fmt.Fprint(h, bieter)
	fmt.Fprint(h, sort)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func adminBieterList(m model.Model) []model.Bieter {
	bieter := make([]model.Bieter, 0, len(m.Bieter))
	for _, v := range m.Bieter {
		bieter = append(bieter, v)
	}
	slices.SortFunc(bieter, func(a, b model.Bieter) int {
		if c := cmp.Compare(a.Nachname, b.Nachname); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Vorname, b.Vorname); c != 0 {
			return c
		}

		return cmp.Compare(a.ID, b.ID)
	})
	return bieter
}

func (s server) handleAdminNew(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bieterID, event := m.BieterCreate()
	if err := write(event); err != nil {
		return fmt.Errorf("write event: %w", err)
	}

	bieter := m.Bieter[bieterID]

	sse := datastar.NewSSE(w, r)

	if err := sse.PatchElementTempl(template.AdminUserTable(adminBieterList(m), getSort(r))); err != nil {
		return fmt.Errorf("render admin user table: %w", err)
	}

	if err := sse.PatchElementTempl(template.AdminBieterEdit(bieter, bieter.InvalidFields())); err != nil {
		return fmt.Errorf("render admin user table: %w", err)
	}

	if err := sse.PatchSignals([]byte(`{"showModal": true}`)); err != nil {
		return fmt.Errorf("patch signal: %w", err)
	}

	return nil
}

func (s server) handleAdminEdit(w http.ResponseWriter, r *http.Request) error {
	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])

	switch r.Method {
	case http.MethodGet:
		m, done := s.model.ForReading()
		defer done()

		bieter, ok := m.Bieter[bietID]
		if !ok {
			return fmt.Errorf("Admin get: edit an non existing bieter")
		}

		sse := datastar.NewSSE(w, r)
		if err := sse.PatchElementTempl(template.AdminBieterEdit(bieter, bieter.InvalidFields())); err != nil {
			return fmt.Errorf("render modal")
		}

		if err := sse.PatchSignals([]byte(`{"showModal": true}`)); err != nil {
			return fmt.Errorf("patch signal: %w", err)
		}

		return nil

	case http.MethodPost:
		m, write, done := s.model.ForWriting()
		defer done()
		bieter, ok := m.Bieter[bietID]
		if !ok {
			return fmt.Errorf("Admin post: edit an non existing bieter")
		}

		bieter, errMsg := parseBieterEdit(r, bieter)
		if errMsg != "" {
			return fmt.Errorf("admin post: parse bieter edit: %s", errMsg)
		}

		if err := write(m.BieterUpdate(bieter)); err != nil {
			return fmt.Errorf("admin post: write bieter update event: %w", err)
		}

		sse := datastar.NewSSE(w, r)
		if err := sse.PatchElementTempl(template.AdminUserTable(adminBieterList(m), getSort(r))); err != nil {
			return fmt.Errorf("render modal")
		}

		if err := sse.PatchSignals([]byte(`{"showModal": false}`)); err != nil {
			return fmt.Errorf("patch signal: %w", err)
		}

		return nil

	default:
		http.Error(w, "Fehler", http.StatusMethodNotAllowed)
		return nil
	}
}

func (s server) handleAdminDelete(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodDelete {
		http.Error(w, "Hier wird nur gelöscht", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])
	if err := write(m.BieterDelete(bietID)); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminAnwesend(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])
	if err := write(m.BieterSetAnwesend(bietID, true)); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminSetCanSelfEdit(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])
	if err := write(m.BieterSetCanSelfEdit(bietID, true)); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminSetCanNotSelfEdit(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])
	if err := write(m.BieterSetCanSelfEdit(bietID, false)); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminAbwesend(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	bietID, _ := strconv.Atoi(mux.Vars(r)["id"])
	if err := write(m.BieterSetAnwesend(bietID, false)); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminResetGebot(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodDelete {
		http.Error(w, "Hier wird nur gelöscht", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	if err := write(m.ResetGebot()); err != nil {
		return err
	}

	bieter := adminBieterList(m)
	return template.AdminUserTable(bieter, getSort(r)).Render(r.Context(), w)
}

func (s server) handleAdminState(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		http.Error(w, "Hier wird nur geupdated", http.StatusMethodNotAllowed)
		return nil
	}

	m, write, done := s.model.ForWriting()
	defer done()

	var input struct {
		State string `json:"state"`
	}
	if err := datastar.ReadSignals(r, &input); err != nil {
		return fmt.Errorf("read signals: %w", err)
	}

	state := model.StateFromAttr(input.State)
	if err := write(m.SetState(state)); err != nil {
		return fmt.Errorf("write new state: %w", err)
	}

	return template.AdminButtons(state).Render(r.Context(), w)
}

func (s server) handleAdminZIP(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Add("Content-Type", "application/zip")
	w.Header().Add("Content-Disposition", `attachment; filename="bieter.zip"`)

	m, done := s.model.ForReading()
	defer done()

	zipW := zip.NewWriter(w)
	defer zipW.Close()

	var bieterList = slices.Collect(maps.Values(m.Bieter))

	fileJaehrlich, err := zipW.Create("Lastschrifteinzug_jaehrlich.csv")
	if err != nil {
		return fmt.Errorf("create csv file for lastschrifteinzug jaehrlich: %w", err)
	}

	if err := writeSEPACSVToZip(fileJaehrlich, bieterList, true); err != nil {
		return fmt.Errorf("write csv file for lastschrifteinzug jaehrlich: %w", err)
	}

	fileMonatlich, err := zipW.Create("Lastschrifteinzug_monatlich.csv")
	if err != nil {
		return fmt.Errorf("create csv file for lastschrifteinzug monatlich: %w", err)
	}

	if err := writeSEPACSVToZip(fileMonatlich, bieterList, false); err != nil {
		return fmt.Errorf("write csv file for lastschrifteinzug monatlich: %w", err)
	}

	return nil
}

func (s server) handleVerteilstellen(w http.ResponseWriter, r *http.Request) error {

	m, done := s.model.ForReading()
	defer done()

	ordered := make(map[model.Verteilstelle][]string)
	for _, bieter := range m.Bieter {
		v := bieter.Verteilstelle
		if _, ok := ordered[v]; !ok {
			ordered[v] = make([]string, 0)
		}
		name := bieter.Name()
		if name == "" {
			continue
		}
		ordered[v] = append(ordered[v], name)
	}

	return template.Verteilstellen(ordered).Render(r.Context(), w)
}

func (s server) handleAdminSendConfirmation(w http.ResponseWriter, r *http.Request) error {
	w.Header().Add("Content-Type", "text/html")
	w.Header().Add("Content-Disposition", "inline")

	if r.Method != http.MethodPost {
		return fmt.Errorf("invalid method")
	}

	m, done := s.model.ForReading()
	defer done()

	mails := make([]*mail.Msg, 0, len(m.Bieter))
	for _, bieter := range m.Bieter {
		if bieter.Gebot.Empty() {
			continue
		}

		text, err := genMailConfirmText(bieter)
		if err != nil {
			return fmt.Errorf("creating mail-text for %s: %w", bieter.Name(), err)
		}

		m, err := mail.CreateMail(s.cfg, bieter.Mail, true, "Gemüsevertrag", text)
		if err != nil {
			return fmt.Errorf("creating mail for %s: %w", bieter.Name(), err)
		}
		mails = append(mails, m)
	}

	if err := mail.SendMails(s.cfg.Debug, mails...); err != nil {
		return fmt.Errorf("sending mails: %w", err)
	}

	fmt.Fprintf(w, `<span class="button is-success" disabled>
	    ✓ Erfolgreich gesendet
	</span>`)
	return nil
}

func genMailConfirmText(bieter model.Bieter) (string, error) {
	data := struct {
		model.Bieter
		Contract string
	}{
		Bieter:   bieter,
		Contract: contract,
	}

	var buf bytes.Buffer
	if err := mailConfigmationTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}

	return buf.String(), nil
}

const contract = `
Der Gemüsevertrag gilt für die gesamten 12 Monate des Gemüsejahres, daher von April bis März.
Ich verpflichte mich, mein Gemüse wöchentlich an der vereinbarten Verteilstelle abzuholen.

Ich respektiere die in den Verteilstellen genannten Anteilsmengen und Abholfristen.
Ich habe keinen Anspruch auf eine bestimmte Menge und Qualität der Produkte.

Sollte es mir vorübergehend nicht möglich sein, meinen Pflichten (Abholung) nachzukommen,
so sorge ich selbst in diesem Zeitraum für einen Ersatz. Im Falle einer Urlaubsvertretung weise ich persönlich in die Abholmodalitäten ein.

Die endgültige Abgabe meines Anteils im laufenden Jahr ist nur möglich, wenn ein anderes Vereinsmitglied,
das bisher keinen Ernteanteil bezieht oder ein neues Mitglied, den oben genannten monatlichen
finanziellen Beitrag für die verbleibenden Monate übernimmt.
Erst ab Abschluss des neuen Gemüsevertrages erfolgt der Lastschrifteinzug von
diesem neuen Mitglied.

Für die Abbuchung meines Beitrages erteile ich ein SEPA-Lastschriftmandat.
Ist eine Abbuchung nicht möglich, so geht die Rückbuchungsgebühr zu meinen Lasten.
`

var mailConfigmationTmpl = MustParse("mailConfirmation", mailConfirmationTmplText)

const mailConfirmationTmplText = `Hallo {{ .Name }},

vielen Dank für den Abschluss des Gemüsevertrags. Hiermit erhältst du alle wichtigen Informationen.

Dein monatlicher Beitrag für den Gemüseanteil ist monatlich {{ .Gebot }}.

{{- if .Jaehrlich }}
Der Betrag für das gesamte Jahr wird am ersten Werktag im April 2026 abgebucht.
{{- else }}
Der monatliche Betrag wird jeweils am ersten Werktag eines Monats abgebucht.
{{- end }}

Du hast dich entschieden dein Gemüse in der Verteilstelle in {{ .Verteilstelle }} abzuholen.

Der vereinbarte Gemüsevertrag lautet:
{{ .Contract }}

Deine SEPA-Mandatsreferenz lautet: 26{{ .ID }}.

Viele Grüße
Der Vorstand
`

func (s server) handleAdminSSE(w http.ResponseWriter, r *http.Request) error {
	sse := datastar.NewSSE(w, r)

	if ok := s.sendAdminButtons(sse, r); !ok {
		return nil
	}

	for events := range s.model.Listen(r.Context()) {
		_ = events
		if !s.sendAdminButtons(sse, r) {
			break
		}

	}
	return nil
}

func (s server) sendAdminButtons(sse *datastar.ServerSentEventGenerator, r *http.Request) bool {
	m, done := s.model.ForReading()
	state := m.State
	done()

	if err := sse.PatchElementTempl(template.AdminUserTable(adminBieterList(m), getSort(r))); err != nil {
		return false
	}

	if err := sse.PatchElementTempl(template.AdminButtons(state)); err != nil {
		return false
	}

	return true
}

func handleStatic() http.Handler {
	files, err := fs.Sub(publicFiles, "files")
	if err != nil {
		// This only happens on startup time.
		panic(err)
	}

	return http.FileServer(http.FS(files))
}

func handleError(handler func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := handler(w, r); err != nil {
			log.Printf("Error: %v", err)
			if err := template.AdminError("Ups, etwas hat nicht geklappt. Bitte veresuche es erneut!").Render(r.Context(), w); err == nil {
				return
			}

			http.Error(w, "Ups, something went wrong", 500)
		}
	}
}

type responselogger struct {
	http.ResponseWriter
	code int
}

func (r *responselogger) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *responselogger) Flush() {
	flusher, ok := r.ResponseWriter.(http.Flusher)
	if !ok {
		return
	}
	flusher.Flush()
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &responselogger{w, 200}
		next.ServeHTTP(writer, r)
		slog.Info("Got request", "method", r.Method, "status", writer.code, "uri", r.RequestURI)
	})
}

func userError(err error) string {
	var errValidation sticky.ValidationError
	if errors.As(err, &errValidation) {
		return errValidation.String()
	}

	return "Unbekannter Fehler"
}

func MustParse(name string, text string) *tt.Template {
	result, err := tt.New("mailConfirmation").Parse(mailConfirmationTmplText)
	if err != nil {
		panic(fmt.Errorf("Parsing template: %v", err))
	}
	return result
}
