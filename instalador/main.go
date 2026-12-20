package main

import (
	"archive/zip"
	"context"
	"crypto/md5"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui.html
var uiHTML string

// ---------- Configuración (instalador.json, junto al .exe) ----------

type Config struct {
	Name     string `json:"nombre"`
	APIKey   string `json:"apiKey"`
	FolderID string `json:"carpetaDrive"`
	APIBase  string `json:"apiBase,omitempty"` // solo para pruebas
	Launcher struct {
		ProfileName string `json:"nombrePerfil"`
		VersionID   string `json:"versionId"`
		JavaArgs    string `json:"javaArgs"`
		Icon        string `json:"icono,omitempty"` // imagen PNG/ICO junto al .exe (p. ej. "icono.ico")
	} `json:"launcher"`
	MavenBase string `json:"mavenBase,omitempty"` // solo para pruebas
	// Extra: carpetas/archivos de .minecraft que NO se apartan (p. ej. [\"saves\"]).
	Protected []string `json:"conservar,omitempty"`
}

var defaultProtected = []string{"saves", "screenshots", "versions", "libraries", "assets", "runtime", "logs", "crash-reports", "webcache", "webcache2"}

func loadConfig() (*Config, error) {
	exe, _ := os.Executable()
	candidates := []string{filepath.Join(filepath.Dir(exe), "instalador.json"), "instalador.json"}
	if p := os.Getenv("CELESTIAL_CONFIG"); p != "" {
		candidates = []string{p}
	}
	var lastErr error
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err != nil {
			lastErr = err
			continue
		}
		b = []byte(strings.TrimPrefix(string(b), "\ufeff"))
		var c Config
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("instalador.json no es un JSON válido: %v", err)
		}
		c.FolderID = parseFolderID(c.FolderID)
		if c.Name == "" {
			c.Name = "Celestial RPG"
		}
		if c.Launcher.ProfileName == "" {
			c.Launcher.ProfileName = c.Name
		}
		if c.MavenBase == "" {
			c.MavenBase = "https://maven.neoforged.net"
		}
		if c.APIBase == "" {
			c.APIBase = "https://www.googleapis.com"
		}
		c.Protected = append(append([]string{}, defaultProtected...), c.Protected...)
		return &c, nil
	}
	return nil, fmt.Errorf("no encuentro instalador.json junto al programa (%v)", lastErr)
}

var reFolder = regexp.MustCompile(`/folders/([A-Za-z0-9_-]+)`)
var reID = regexp.MustCompile(`^[A-Za-z0-9_-]{10,}$`)

func parseFolderID(s string) string {
	s = strings.TrimSpace(s)
	if m := reFolder.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	if u, err := url.Parse(s); err == nil && u.Query().Get("id") != "" {
		return u.Query().Get("id")
	}
	if reID.MatchString(s) {
		return s
	}
	return ""
}

// ---------- Estado compartido con la interfaz ----------

type State struct {
	mu         sync.Mutex
	Phase      string   `json:"phase"` // idle, listing, cleaning, downloading, launcher, done, error
	Message    string   `json:"message"`
	Error      string   `json:"error"`
	TotalFiles int      `json:"totalFiles"`
	DoneFiles  int      `json:"doneFiles"`
	Skipped    int      `json:"skipped"`
	TotalBytes int64    `json:"totalBytes"`
	DoneBytes  int64    `json:"doneBytes"`
	Active     []string `json:"active"`
	Log        []string `json:"log"`
	Backup     string   `json:"backup"`
	Running    bool     `json:"running"`
}

var st = &State{Phase: "idle"}

func (s *State) logf(format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	s.mu.Lock()
	s.Log = append(s.Log, time.Now().Format("15:04:05")+"  "+line)
	if len(s.Log) > 400 {
		s.Log = s.Log[len(s.Log)-400:]
	}
	s.mu.Unlock()
	fmt.Println(line)
}

func (s *State) set(f func(*State)) {
	s.mu.Lock()
	f(s)
	s.mu.Unlock()
}

func (s *State) snapshot() *State {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &State{Phase: s.Phase, Message: s.Message, Error: s.Error, TotalFiles: s.TotalFiles,
		DoneFiles: s.DoneFiles, Skipped: s.Skipped, TotalBytes: s.TotalBytes, Backup: s.Backup, Running: s.Running}
	c.Active = append([]string{}, s.Active...)
	if len(s.Log) > 60 {
		c.Log = append([]string{}, s.Log[len(s.Log)-60:]...)
	} else {
		c.Log = append([]string{}, s.Log...)
	}
	c.DoneBytes = atomic.LoadInt64(&s.DoneBytes)
	return c
}

// ---------- Cliente de Google Drive ----------

type remoteFile struct {
	Rel  string
	ID   string
	Size int64
	MD5  string
	Pack bool   // paquete .celestialpack (un zip que se descomprime dentro de Top)
	Top  string // carpeta de .minecraft que rellena el paquete (mods, config…)
}

// Un paquete se llama <carpeta>.celestialpack o <carpeta>.<n>.celestialpack (si una carpeta va en varios).
var rePack = regexp.MustCompile(`(?i)^(.+?)(?:\.\d+)?\.celestialpack$`)

type driveItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Size     string `json:"size"`
	MD5      string `json:"md5Checksum"`
}

type Drive struct {
	cfg  *Config
	http *http.Client
}

const folderMime = "application/vnd.google-apps.folder"

var invalidChars = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]`)

func safeName(n string) string {
	n = invalidChars.ReplaceAllString(n, "_")
	n = strings.TrimRight(n, ". ")
	if n == "" || n == "." || n == ".." {
		return "_"
	}
	return n
}

func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	reason := ""
	if len(e.Error.Errors) > 0 {
		reason = e.Error.Errors[0].Reason
	}
	msg := e.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(b))
	}
	// Google a veces responde con una página HTML "Sorry… automated queries" (bloqueo temporal por ritmo).
	low := strings.ToLower(string(b))
	if reason == "" && (strings.Contains(low, "automated queries") || strings.Contains(low, "<html")) {
		reason = "blocked"
		msg = "Google ha pedido esperar un poco (demasiadas peticiones seguidas)"
	}
	return &httpErr{Code: resp.StatusCode, Reason: reason, Msg: msg}
}

type httpErr struct {
	Code   int
	Reason string
	Msg    string
}

func (e *httpErr) Error() string {
	return fmt.Sprintf("Drive respondió %d (%s): %s", e.Code, e.Reason, e.Msg)
}

func (d *Drive) listFolder(ctx context.Context, id string) ([]driveItem, error) {
	var out []driveItem
	token := ""
	for {
		q := url.Values{}
		q.Set("q", fmt.Sprintf("'%s' in parents and trashed = false", id))
		q.Set("fields", "nextPageToken,files(id,name,mimeType,size,md5Checksum)")
		q.Set("pageSize", "1000")
		q.Set("supportsAllDrives", "true")
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("key", d.cfg.APIKey)
		if token != "" {
			q.Set("pageToken", token)
		}
		var page struct {
			Next  string      `json:"nextPageToken"`
			Files []driveItem `json:"files"`
		}
		err := withRetry(ctx, 8, func() error {
			pace(ctx)
			req, _ := http.NewRequestWithContext(ctx, "GET", d.cfg.APIBase+"/drive/v3/files?"+q.Encode(), nil)
			resp, err := d.http.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				return apiError(resp)
			}
			return json.NewDecoder(resp.Body).Decode(&page)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page.Files...)
		if page.Next == "" {
			return out, nil
		}
		token = page.Next
	}
}

// walk recorre la carpeta de Drive entera y devuelve la lista plana de archivos.
func (d *Drive) walk(ctx context.Context, rootID string) ([]remoteFile, error) {
	var files []remoteFile
	type job struct{ id, rel string }
	queue := []job{{rootID, ""}}
	for len(queue) > 0 {
		j := queue[0]
		queue = queue[1:]
		items, err := d.listFolder(ctx, j.id)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, it := range items {
			name := safeName(it.Name)
			rel := name
			if j.rel != "" {
				rel = j.rel + "/" + name
			}
			key := strings.ToLower(rel)
			if seen[key] {
				st.logf("AVISO: nombre duplicado en Drive, se ignora: %s", rel)
				continue
			}
			seen[key] = true
			switch {
			case it.MimeType == folderMime:
				queue = append(queue, job{it.ID, rel})
			case strings.HasPrefix(it.MimeType, "application/vnd.google-apps."):
				st.logf("AVISO: se ignora %s (documento de Google, no es un archivo)", rel)
			default:
				var size int64
				fmt.Sscan(it.Size, &size)
				rf := remoteFile{Rel: rel, ID: it.ID, Size: size, MD5: strings.ToLower(it.MD5)}
				if j.rel == "" {
					if m := rePack.FindStringSubmatch(name); m != nil && !strings.ContainsAny(m[1], `/\`) {
						rf.Pack, rf.Top = true, m[1]
					}
				}
				files = append(files, rf)
			}
		}
		st.set(func(s *State) { s.Message = fmt.Sprintf("Leyendo Drive… %d archivos encontrados", len(files)) })
	}
	sort.Slice(files, func(a, b int) bool { return files[a].Rel < files[b].Rel })
	return files, nil
}

// onBlocked avisa (y pausa a todos los hilos) cuando Google pide esperar.
var onBlocked func(wait time.Duration)

// ---- Ritmo de peticiones: evita el bloqueo "automated queries" de Google ----
var (
	paceMu     sync.Mutex
	paceNext   time.Time
	pauseUntil time.Time
)

func pace(ctx context.Context) {
	paceMu.Lock()
	now := time.Now()
	t := paceNext
	if pauseUntil.After(t) {
		t = pauseUntil
	}
	if t.Before(now) {
		t = now
	}
	paceNext = t.Add(250 * time.Millisecond)
	paceMu.Unlock()
	if d := time.Until(t); d > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
}

func withRetry(ctx context.Context, tries int, f func() error) error {
	var err error
	for i := 0; i < tries; i++ {
		if err = f(); err == nil {
			return nil
		}
		var he *httpErr
		wait := time.Duration(i+1) * 2 * time.Second
		if errors.As(err, &he) {
			switch {
			case he.Code == 400 || he.Code == 401 || he.Code == 404:
				return err
			case he.Code == 403 && he.Reason == "blocked", he.Code == 429:
				wait = time.Duration(i+1) * 40 * time.Second
				if onBlocked != nil {
					onBlocked(wait)
				}
			case he.Code == 403 && (he.Reason == "downloadQuotaExceeded" || he.Reason == "rateLimitExceeded" || he.Reason == "userRateLimitExceeded"):
				wait = time.Duration(i+1) * 15 * time.Second
			case he.Code == 403:
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return err
}

type countReader struct {
	r io.Reader
	n *int64
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	atomic.AddInt64(c.n, int64(n))
	return n, err
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// download baja un archivo a <dest>.celestial-part y lo renombra al terminar (reemplaza el existente).
// Si la descarga se corta, se reanuda desde donde iba (cabecera Range) en vez de empezar de cero.
func (d *Drive) download(ctx context.Context, f remoteFile, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	part := dest + ".celestial-part"
	return withRetry(ctx, 8, func() error {
		pace(ctx)
		counted := int64(0) // bytes que este intento ha sumado al contador global
		keep := true        // conservar el parcial para reanudar
		attempt := func() error {
			var start int64
			if fi, err := os.Stat(part); err == nil && f.Size > 0 && fi.Size() > 0 && fi.Size() <= f.Size {
				start = fi.Size()
			}
			if start < f.Size || f.Size == 0 {
				u := fmt.Sprintf("%s/drive/v3/files/%s?alt=media&supportsAllDrives=true&acknowledgeAbuse=true&key=%s", d.cfg.APIBase, f.ID, url.QueryEscape(d.cfg.APIKey))
				req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
				if start > 0 {
					req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
				}
				resp, err := d.http.Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 && resp.StatusCode != 206 {
					return apiError(resp)
				}
				if start > 0 && resp.StatusCode != 206 {
					start = 0 // el servidor ignoró Range: empezar de cero
				}
				var out *os.File
				if start > 0 {
					out, err = os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0o644)
				} else {
					out, err = os.Create(part)
				}
				if err != nil {
					return err
				}
				if start > 0 {
					atomic.AddInt64(&st.DoneBytes, start)
					counted += start
				}
				n, err := io.Copy(out, countReader{resp.Body, &st.DoneBytes})
				counted += n
				cerr := out.Close()
				if err != nil {
					return err
				}
				if cerr != nil {
					return cerr
				}
			} else {
				atomic.AddInt64(&st.DoneBytes, start) // ya estaba completo en disco
				counted += start
			}
			fi, err := os.Stat(part)
			if err != nil {
				return err
			}
			if f.Size > 0 && fi.Size() != f.Size {
				if fi.Size() > f.Size {
					keep = false
				}
				return fmt.Errorf("tamaño incorrecto (%d de %d bytes)", fi.Size(), f.Size)
			}
			if f.MD5 != "" {
				if m, err := fileMD5(part); err != nil || m != f.MD5 {
					keep = false
					return errors.New("la descarga llegó corrupta (MD5 distinto)")
				}
			}
			return nil
		}
		if err := attempt(); err != nil {
			atomic.AddInt64(&st.DoneBytes, -counted) // se reintenta: deshacer lo contado
			if !keep {
				os.Remove(part)
			}
			return err
		}
		return os.Rename(part, dest)
	})
}

// Archivos que ha instalado cada paquete en esta ejecución (nombre del paquete -> rutas dentro de .minecraft).
var (
	packFilesMu sync.Mutex
	packFiles   = map[string][]string{}
)

func setPackFiles(rel string, names []string) {
	packFilesMu.Lock()
	packFiles[rel] = names
	packFilesMu.Unlock()
}

// installPack baja un paquete .celestialpack y lo descomprime dentro de .minecraft/<Top>.
// Devuelve skipped=true si ya estaba instalado en un intento anterior.
func (d *Drive) installPack(ctx context.Context, f remoteFile, root string) (bool, error) {
	dir := filepath.Join(root, ".celestial-packs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	base := safeName(f.Rel)
	done := filepath.Join(dir, base+"."+f.MD5+".done")
	if f.MD5 != "" {
		if b, err := os.ReadFile(done); err == nil {
			var names []string
			if json.Unmarshal(b, &names) == nil && len(names) > 0 {
				setPackFiles(f.Rel, names)
			}
			atomic.AddInt64(&st.DoneBytes, f.Size)
			return true, nil
		}
	}
	zp := filepath.Join(dir, base)
	have := false
	if fi, err := os.Stat(zp); err == nil && fi.Size() == f.Size && f.MD5 != "" {
		if m, err := fileMD5(zp); err == nil && m == f.MD5 {
			have = true
			atomic.AddInt64(&st.DoneBytes, f.Size)
		}
	}
	if !have {
		if err := d.download(ctx, f, zp); err != nil {
			return false, err
		}
	}
	st.set(func(s *State) { s.Message = "Descomprimiendo " + f.Rel + "…" })
	names, err := extractPack(zp, root, f.Top)
	if err != nil {
		os.Remove(zp) // si estuviera dañado, se vuelve a bajar en el siguiente intento
		return false, fmt.Errorf("no se puede abrir el paquete: %v", err)
	}
	_ = os.Remove(zp)
	setPackFiles(f.Rel, names)
	nb, _ := json.Marshal(names)
	_ = os.WriteFile(done, nb, 0o644)
	return false, nil
}

// extractPack descomprime el zip dentro de root. Todas las entradas deben colgar de <top>/ (sin salirse de ahí).
func extractPack(zipPath, root, top string) ([]string, error) {
	var extracted []string
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	base := filepath.Join(root, filepath.FromSlash(top))
	for _, zf := range zr.File {
		name := strings.ReplaceAll(zf.Name, "\\", "/")
		if name == "" {
			continue
		}
		if name != top+"/" && !strings.HasPrefix(name, top+"/") {
			return nil, fmt.Errorf("entrada fuera de «%s»: %s", top, zf.Name)
		}
		target := filepath.Join(root, filepath.FromSlash(name))
		if target != base && !strings.HasPrefix(target, base+string(os.PathSeparator)) {
			return nil, fmt.Errorf("ruta no permitida: %s", zf.Name)
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("enlace simbólico no permitido: %s", zf.Name)
		}
		if zf.FileInfo().IsDir() || strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return nil, err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		extracted = append(extracted, name)
	}
	return extracted, nil
}

// ---------- Instalación ----------

// keepInPlace: lo que nunca se aparta (archivos del launcher/cuentas, versiones, librerías…).
func keepInPlace(cfg *Config, name string) bool {
	low := strings.ToLower(name)
	if strings.HasPrefix(low, "launcher_") || strings.HasPrefix(low, "celestial-backup-") || strings.HasPrefix(low, "antes de celestial rpg") || strings.HasPrefix(low, "antes de actualizar celestial rpg") ||
		low == ".celestial-install.json" || low == "options.txt.antes-de-celestial-rpg" || low == ".celestial-packs" || strings.HasSuffix(low, ".celestial-bak") || strings.HasSuffix(low, ".celestial-part") {
		return true
	}
	for _, p := range cfg.Protected {
		if strings.EqualFold(p, name) {
			return true
		}
	}
	return false
}

func looksLikeMinecraft(root string) bool {
	for _, n := range []string{"launcher_profiles.json", "versions", "mods", "options.txt", "saves"} {
		if _, err := os.Stat(filepath.Join(root, n)); err == nil {
			return true
		}
	}
	return false
}

func validateRoot(root string) error {
	root = filepath.Clean(root)
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return errors.New("esa carpeta no existe")
	}
	if filepath.Dir(root) == root {
		return errors.New("no puedes usar la raíz de un disco")
	}
	low := strings.ToLower(root)
	for _, bad := range []string{`c:\windows`, `c:\program files`, `c:\program files (x86)`} {
		if low == bad || strings.HasPrefix(low, bad+`\`) {
			return errors.New("esa carpeta del sistema no se puede usar")
		}
	}
	return nil
}

func install(cfg *Config, root string, ramGB int, mode string) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	fail := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		st.logf("ERROR: %s", msg)
		st.set(func(s *State) { s.Phase = "error"; s.Error = msg; s.Running = false; s.Active = nil })
	}
	d := &Drive{cfg: cfg, http: &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 60 * time.Second, TLSHandshakeTimeout: 20 * time.Second,
		MaxIdleConnsPerHost: 8,
	}}}
	onBlocked = func(wait time.Duration) {
		paceMu.Lock()
		if u := time.Now().Add(wait); u.After(pauseUntil) {
			pauseUntil = u
		}
		paceMu.Unlock()
		st.logf("Google pide esperar un poco: se reintenta solo en %d s (no cierres el instalador).", int(wait.Seconds()))
	}

	// 1) Listar Drive. Si falla aquí NO se toca nada del ordenador.
	st.set(func(s *State) { s.Phase = "listing"; s.Message = "Leyendo la carpeta de Drive…" })
	st.logf("Leyendo la carpeta de Drive…")
	files, err := d.walk(ctx, cfg.FolderID)
	if err != nil {
		fail("No he podido leer la carpeta de Drive: %v", err)
		return
	}
	if len(files) == 0 {
		fail("La carpeta de Drive está vacía o no es pública (compártela como «cualquiera con el enlace»). No se ha tocado nada.")
		return
	}
	allFiles := files
	packFilesMu.Lock()
	packFiles = map[string][]string{}
	packFilesMu.Unlock()
	var oldMan *manifest
	incr := map[string]bool{} // carpetas que se actualizan paquete a paquete (sin apartarlas enteras)
	var moveList []string     // archivos viejos de los paquetes cambiados (se apartan uno a uno)
	if mode == "update" {
		man := readManifest(root)
		if man == nil {
			fail("No encuentro una instalación hecha con este instalador en esa carpeta. Usa «Instalar». No se ha tocado nada.")
			return
		}
		changedTops := map[string]bool{}
		changedLoose := map[string]bool{}
		now := map[string]bool{}
		for _, f := range files {
			now[f.Rel] = true
			if old, ok := man.Files[f.Rel]; ok && old == f.MD5 && f.MD5 != "" {
				continue
			}
			if t := topOf(f); t != "" {
				changedTops[t] = true
			} else {
				changedLoose[f.Rel] = true
			}
		}
		for rel := range man.Files {
			if !now[rel] { // algo que ya no está en Drive
				if t := topOfRel(rel); t != "" {
					changedTops[t] = true
				}
			}
		}
		oldMan = man
		// Carpeta con varios paquetes (mods): si conocemos los archivos de cada paquete viejo, solo se
		// reemplazan los paquetes que han cambiado. Si falta algún dato, se usa el método de siempre.
		isPackRel := func(rel string) bool { return !strings.Contains(rel, "/") && rePack.MatchString(rel) }
		for t := range changedTops {
			if keepInPlace(cfg, t) || t == "" || strings.ContainsAny(t, `/\`) || t == "." || t == ".." {
				continue
			}
			newPacks, oldPacks, ok := 0, 0, true
			for _, f := range files {
				if f.Pack && f.Top == t {
					newPacks++
				}
			}
			for rel := range man.Files {
				if isPackRel(rel) && topOfRel(rel) == t {
					oldPacks++
					if len(man.Packs[rel]) == 0 {
						ok = false
					}
				}
			}
			if ok && newPacks >= 2 && oldPacks >= 2 {
				incr[t] = true
			}
		}
		changedPack := func(f remoteFile) bool {
			old, ok := man.Files[f.Rel]
			return !(ok && old == f.MD5 && f.MD5 != "")
		}
		for rel, md5s := range man.Files {
			t := topOfRel(rel)
			if !incr[t] || !isPackRel(rel) {
				continue
			}
			stillThere := false
			for _, f := range files {
				if f.Rel == rel {
					stillThere = !changedPack(f)
					break
				}
			}
			_ = md5s
			if !stillThere { // paquete cambiado o que ya no está en Drive
				moveList = append(moveList, man.Packs[rel]...)
			}
		}
		var sel []remoteFile
		for _, f := range files {
			t := topOf(f)
			if t != "" && changedTops[t] {
				if incr[t] && f.Pack && !changedPack(f) {
					continue // paquete sin cambios: no se baja ni se toca
				}
				sel = append(sel, f)
			} else if t == "" && changedLoose[f.Rel] {
				sel = append(sel, f)
			}
		}
		if _, err := os.Stat(filepath.Join(root, ".celestial-install.json")); len(sel) == 0 && len(moveList) == 0 && err != nil {
			st.logf("Todo está al día: no hay nada que actualizar.")
			st.set(func(s *State) {
				s.Phase = "done"
				s.Message = "Ya estás al día: no hay nada que actualizar"
				s.Running = false
			})
			return
		}
		var names []string
		for t := range changedTops {
			names = append(names, t)
		}
		sort.Strings(names)
		st.logf("Cambios en Drive: %s%s", strings.Join(names, ", "), map[bool]string{true: " + archivos sueltos", false: ""}[len(changedLoose) > 0])
		for t := range incr {
			n := 0
			for _, f := range sel {
				if f.Pack && f.Top == t {
					n++
				}
			}
			st.logf("«%s»: solo se reemplazan %d paquetes (los demás no han cambiado).", t, n)
		}
		files = sel
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	st.set(func(s *State) { s.TotalFiles = len(files); s.TotalBytes = total; s.DoneFiles = 0; s.DoneBytes = 0 })
	st.logf("Encontrados %d archivos (%.1f MB).", len(files), float64(total)/1e6)

	// comprobación de espacio libre (solo informativa en Windows/Linux si está disponible)
	if free, ok := freeSpace(root); ok && free < uint64(total)+200<<20 {
		fail("No hay espacio suficiente en el disco: hacen falta %.1f GB y hay %.1f GB libres. No se ha tocado nada.", float64(total)/1e9, float64(free)/1e9)
		return
	}

	// 2) Limpieza: las carpetas que vienen en Drive se mueven a una copia de seguridad.
	st.set(func(s *State) { s.Phase = "cleaning"; s.Message = "Apartando lo antiguo…" })
	backupPrefix := "Antes de Celestial RPG ("
	if mode == "update" {
		backupPrefix = "Antes de actualizar Celestial RPG ("
	}
	backup := filepath.Join(root, backupPrefix+time.Now().Format("2006-01-02 15.04.05")+")")
	marker := filepath.Join(root, ".celestial-install.json")
	resuming := false
	if b, err := os.ReadFile(marker); err == nil {
		var m struct{ Backup string }
		_ = json.Unmarshal(b, &m)
		resuming = true
		if m.Backup != "" {
			backup = m.Backup
		}
		st.logf("Había una instalación a medias: se reanuda sin volver a apartar nada.")
	}
	if !resuming {
		tops := map[string]bool{}
		for _, f := range files {
			if f.Pack {
				tops[f.Top] = true
			} else if i := strings.Index(f.Rel, "/"); i > 0 {
				tops[f.Rel[:i]] = true
			}
		}
		var names []string
		for t := range tops {
			names = append(names, t)
		}
		sort.Strings(names)
		moved := 0
		for _, name := range names {
			if keepInPlace(cfg, name) {
				st.logf("«%s» está protegida: se copia por encima sin borrar nada.", name)
				continue
			}
			if incr[name] {
				continue // se aparta archivo a archivo más abajo
			}
			if _, err := os.Stat(filepath.Join(root, name)); err != nil {
				continue
			}
			if err := os.MkdirAll(backup, 0o755); err != nil {
				fail("No puedo crear la copia de seguridad: %v", err)
				return
			}
			if err := os.Rename(filepath.Join(root, name), filepath.Join(backup, name)); err != nil {
				fail("No he podido apartar «%s» (¿tienes Minecraft o el launcher abiertos?): %v", name, err)
				return
			}
			moved++
		}
		if len(moveList) > 0 {
			n := 0
			for _, name := range moveList {
				n2 := strings.ReplaceAll(name, "\\", "/")
				if n2 == "" || strings.Contains(n2, "..") || strings.HasPrefix(n2, "/") || !incr[topOfRelPath(n2)] {
					continue
				}
				src := filepath.Join(root, filepath.FromSlash(n2))
				if fi, err := os.Stat(src); err != nil || fi.IsDir() {
					continue
				}
				dst := filepath.Join(backup, filepath.FromSlash(n2))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					fail("No puedo crear la copia de seguridad: %v", err)
					return
				}
				if err := os.Rename(src, dst); err != nil {
					fail("No he podido apartar «%s» (¿tienes Minecraft o el launcher abiertos?): %v", n2, err)
					return
				}
				n++
			}
			st.logf("Apartados %d archivos antiguos de los paquetes cambiados.", n)
		}
		st.logf("Apartadas %d carpetas antiguas a la copia de seguridad.", moved)
	}
	if _, err := os.Stat(backup); err == nil {
		st.set(func(s *State) { s.Backup = backup })
	}
	if !resuming {
		mb, _ := json.Marshal(map[string]string{"Backup": backup})
		_ = os.WriteFile(marker, mb, 0o644)
	}

	// 3) Descargar.
	st.set(func(s *State) { s.Phase = "downloading"; s.Message = "Descargando…" })
	jobs := make(chan remoteFile)
	var wg sync.WaitGroup
	var firstErr atomic.Value
	dctx, dcancel := context.WithCancel(ctx)
	defer dcancel()
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				if dctx.Err() != nil {
					continue
				}
				dest := filepath.Join(root, filepath.FromSlash(f.Rel))
				st.set(func(s *State) { s.Active = append(s.Active, f.Rel) })
				skipped := false
				var derr error
				if f.Pack {
					skipped, derr = d.installPack(dctx, f, root)
				} else if fi, err := os.Stat(dest); err == nil && !fi.IsDir() && fi.Size() == f.Size && f.MD5 != "" {
					if m, err := fileMD5(dest); err == nil && m == f.MD5 {
						skipped = true
						atomic.AddInt64(&st.DoneBytes, f.Size)
					}
				}
				if !skipped && !f.Pack && derr == nil {
					if fi, err := os.Stat(dest); err == nil && fi.IsDir() {
						derr = fmt.Errorf("«%s» es una carpeta en tu PC y un archivo en Drive", f.Rel)
					} else {
						derr = d.download(dctx, f, dest)
					}
				}
				st.set(func(s *State) {
					for i, a := range s.Active {
						if a == f.Rel {
							s.Active = append(s.Active[:i], s.Active[i+1:]...)
							break
						}
					}
					if derr == nil {
						s.DoneFiles++
						if skipped {
							s.Skipped++
						}
					}
				})
				if derr != nil {
					firstErr.CompareAndSwap(nil, fmt.Errorf("%s: %v", f.Rel, derr))
					dcancel()
				}
			}
		}()
	}
	for _, f := range files {
		jobs <- f
	}
	close(jobs)
	wg.Wait()
	if e := firstErr.Load(); e != nil {
		fail("Fallo descargando %v. Puedes volver a pulsar Instalar: lo ya descargado no se repite.", e)
		return
	}

	// 3b) Resource packs / idioma en options.txt.
	if mode != "update" {
		applyOptions(root)
		applyForcedFiles(root)
	}

	// 4) Perfil del launcher.
	_ = os.Remove(marker)
	_ = os.RemoveAll(filepath.Join(root, ".celestial-packs"))
	st.set(func(s *State) { s.Phase = "launcher"; s.Message = "Preparando el launcher…"; s.Active = nil })
	if err := ensureNeoForge(cfg, root); err != nil {
		st.logf("AVISO: no se ha podido instalar NeoForge automáticamente: %v", err)
		st.logf("Instálalo a mano (NeoForge %s para Minecraft 1.21.1, desde neoforged.net) y abre el launcher.", strings.TrimPrefix(strings.TrimSpace(cfg.Launcher.VersionID), "neoforge-"))
	}
	if mode != "update" {
		if err := setupLauncher(cfg, root, ramGB); err != nil {
			st.logf("AVISO: no se ha podido crear el perfil del launcher: %v", err)
		}
	}
	if err := writeManifest(root, allFiles, oldMan); err != nil {
		st.logf("AVISO: no he podido guardar los datos de la instalación (el botón Actualizar no funcionará): %v", err)
	}

	snap := st.snapshot()
	st.logf("Listo: %d archivos (%d ya estaban al día).", snap.DoneFiles, snap.Skipped)
	msg := "Instalación completada"
	if mode == "update" {
		msg = "Actualización completada"
	}
	st.set(func(s *State) { s.Phase = "done"; s.Message = msg; s.Running = false })
}

// ---------- Datos de la instalación (para Actualizar / Desinstalar) ----------

type manifest struct {
	Files map[string]string   `json:"files"`           // nombre en Drive -> MD5
	Packs map[string][]string `json:"packs,omitempty"` // paquete -> archivos que instaló (rutas dentro de .minecraft)
	Tops  []string            `json:"tops"`
	When  string              `json:"when"`
}

func topOfRel(rel string) string {
	if !strings.Contains(rel, "/") {
		if m := rePack.FindStringSubmatch(rel); m != nil {
			return m[1]
		}
		return ""
	}
	return rel[:strings.Index(rel, "/")]
}

func topOf(f remoteFile) string {
	if f.Pack {
		return f.Top
	}
	return topOfRel(f.Rel)
}

func readManifest(root string) *manifest {
	b, err := os.ReadFile(filepath.Join(root, ".celestial-installed.json"))
	if err != nil {
		return nil
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil || len(m.Files) == 0 {
		return nil
	}
	return &m
}

func topOfRelPath(p string) string {
	if i := strings.Index(p, "/"); i > 0 {
		return p[:i]
	}
	return ""
}

func writeManifest(root string, files []remoteFile, old *manifest) error {
	m := manifest{Files: map[string]string{}, Packs: map[string][]string{}, When: time.Now().Format(time.RFC3339)}
	packFilesMu.Lock()
	for _, f := range files {
		if !f.Pack {
			continue
		}
		if names, ok := packFiles[f.Rel]; ok && len(names) > 0 {
			m.Packs[f.Rel] = names
		} else if old != nil && old.Files[f.Rel] == f.MD5 && len(old.Packs[f.Rel]) > 0 {
			m.Packs[f.Rel] = old.Packs[f.Rel] // paquete que no ha cambiado: se conserva su lista
		}
	}
	packFilesMu.Unlock()
	tops := map[string]bool{}
	for _, f := range files {
		m.Files[f.Rel] = f.MD5
		if t := topOf(f); t != "" {
			tops[t] = true
		}
	}
	for t := range tops {
		m.Tops = append(m.Tops, t)
	}
	sort.Strings(m.Tops)
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(filepath.Join(root, ".celestial-installed.json"), b, 0o644)
}

// uninstall borra lo que instaló el modpack y devuelve lo que el jugador tenía antes (copia «Antes de Celestial RPG»).
func uninstall(cfg *Config, root string) {
	fail := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		st.logf("ERROR: %s", msg)
		st.set(func(s *State) { s.Phase = "error"; s.Error = msg; s.Running = false; s.Active = nil })
	}
	man := readManifest(root)
	if man == nil {
		fail("No encuentro los datos de una instalación hecha con este instalador en esa carpeta. No se ha tocado nada.")
		return
	}
	st.set(func(s *State) { s.Phase = "cleaning"; s.Message = "Desinstalando…" })
	for _, t := range man.Tops {
		if keepInPlace(cfg, t) || t == "" || strings.ContainsAny(t, `/\`) || t == "." || t == ".." {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, t)); err != nil {
			fail("No he podido borrar «%s» (¿tienes Minecraft o el launcher abiertos?): %v", t, err)
			return
		}
		st.logf("Borrada «%s».", t)
	}
	for rel, md5s := range man.Files {
		if topOfRel(rel) != "" || strings.Contains(rel, "/") {
			continue
		}
		p := filepath.Join(root, rel)
		if m, err := fileMD5(p); err == nil && m == md5s {
			_ = os.Remove(p)
			st.logf("Borrado «%s».", rel)
		}
	}
	// restaurar la copia más antigua (lo que tenía el jugador antes de instalar)
	ents, _ := os.ReadDir(root)
	var backups []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), "Antes de Celestial RPG (") {
			backups = append(backups, e.Name())
		}
	}
	sort.Strings(backups)
	if len(backups) > 0 {
		bk := filepath.Join(root, backups[0])
		items, _ := os.ReadDir(bk)
		restored := 0
		for _, it := range items {
			dst := filepath.Join(root, it.Name())
			src := filepath.Join(bk, it.Name())
			if it.Name() == "options.txt" {
				if b, err := os.ReadFile(src); err == nil && os.WriteFile(dst, b, 0o644) == nil {
					_ = os.Remove(src)
					restored++
				}
				continue
			}
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			if os.Rename(src, dst) == nil {
				restored++
			}
		}
		st.logf("Recuperado de «%s»: %d elementos.", backups[0], restored)
		if rest, _ := os.ReadDir(bk); len(rest) == 0 {
			_ = os.Remove(bk)
		}
	}
	for _, rel := range []string{"options.txt", "diorama/config.json"} {
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if b, err := os.ReadFile(dst + ".antes-de-celestial-rpg"); err == nil {
			if os.WriteFile(dst, b, 0o644) == nil {
				_ = os.Remove(dst + ".antes-de-celestial-rpg")
				st.logf("Restaurado tu «%s» anterior.", rel)
			}
		}
	}
	// quitar el perfil del launcher
	lp := filepath.Join(root, "launcher_profiles.json")
	if b, err := os.ReadFile(lp); err == nil {
		data := map[string]any{}
		if json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\ufeff")), &data) == nil {
			if profiles, _ := data["profiles"].(map[string]any); profiles != nil {
				if _, ok := profiles["celestial-rpg"]; ok {
					delete(profiles, "celestial-rpg")
					if nb, err := json.MarshalIndent(data, "", "  "); err == nil {
						_ = os.WriteFile(lp+".celestial-bak", b, 0o644)
						if os.WriteFile(lp, nb, 0o644) == nil {
							st.logf("Perfil «%s» quitado del launcher.", cfg.Launcher.ProfileName)
						}
					}
				}
			}
		}
	}
	_ = os.Remove(filepath.Join(root, ".celestial-installed.json"))
	_ = os.Remove(filepath.Join(root, ".celestial-install.json"))
	_ = os.RemoveAll(filepath.Join(root, ".celestial-packs"))
	st.logf("Tus mundos, capturas y cuentas no se han tocado.")
	st.set(func(s *State) {
		s.Phase = "done"
		s.Message = "Desinstalación completada"
		s.Running = false
		s.Active = nil
	})
}

var xmxRe = regexp.MustCompile(`-Xmx\S+`)

func xmxOf(args string) string {
	if s := xmxRe.FindString(args); s != "" {
		return strings.TrimPrefix(s, "-Xmx")
	}
	return "por defecto"
}

// withXmx sustituye (o añade) -Xmx en los argumentos de Java según la RAM elegida (GB).
func withXmx(args string, gb int) string {
	if gb < 2 || gb > 64 {
		return args
	}
	x := fmt.Sprintf("-Xmx%dG", gb)
	if xmxRe.MatchString(args) {
		return xmxRe.ReplaceAllString(args, x)
	}
	return strings.TrimSpace(x + " " + args)
}

func ramOptions(cfg *Config) map[string]any {
	total := totalRAMGB()
	def := 6
	if v, err := strconv.Atoi(strings.TrimSuffix(xmxOf(cfg.Launcher.JavaArgs), "G")); err == nil && v >= 2 {
		def = v
	}
	max := 16
	if total > 0 {
		max = total - 2
		if max > 32 {
			max = 32
		}
		if max < 4 {
			max = 4
		}
	}
	if def > max {
		def = max
	}
	return map[string]any{"min": 4, "max": max, "def": def, "total": total}
}

func setupLauncher(cfg *Config, root string, ramGB int) error {
	vid := strings.TrimSpace(cfg.Launcher.VersionID)
	if vid == "" {
		st.logf("Perfil del launcher: pendiente de configurar (versionId vacío en instalador.json).")
		return nil
	}
	if _, err := os.Stat(filepath.Join(root, "versions", vid)); err != nil {
		st.logf("AVISO: la versión «%s» no está en la carpeta versions. Instálala (NeoForge) para poder jugar.", vid)
	}
	path := filepath.Join(root, "launcher_profiles.json")
	data := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\ufeff")), &data); err != nil {
			return fmt.Errorf("launcher_profiles.json ilegible: %v", err)
		}
		_ = os.WriteFile(path+".celestial-bak", b, 0o644)
	} else {
		data["version"] = 3
		data["settings"] = map[string]any{}
	}
	profiles, _ := data["profiles"].(map[string]any)
	if profiles == nil {
		profiles = map[string]any{}
		data["profiles"] = profiles
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	p, _ := profiles["celestial-rpg"].(map[string]any)
	if p == nil {
		p = map[string]any{"created": now, "icon": "Grass", "type": "custom"}
	}
	if ic := iconData(cfg); ic != "" {
		p["icon"] = ic
	}
	p["name"] = cfg.Launcher.ProfileName
	p["lastVersionId"] = vid
	p["gameDir"] = root
	p["lastUsed"] = now
	if args := withXmx(cfg.Launcher.JavaArgs, ramGB); args != "" {
		p["javaArgs"] = args
		st.logf("Memoria asignada al juego: %s", xmxOf(args))
	}
	profiles["celestial-rpg"] = p
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return err
	}
	st.logf("Perfil «%s» creado en el launcher.", cfg.Launcher.ProfileName)
	return nil
}

// ---------- Servidor local de la interfaz ----------

func defaultMinecraftDir() string {
	if a := os.Getenv("APPDATA"); a != "" {
		return filepath.Join(a, ".minecraft")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".minecraft")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func main() {
	cfg, cfgErr := loadConfig()
	mux := http.NewServeMux()
	token := fmt.Sprintf("%x", time.Now().UnixNano())

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, strings.ReplaceAll(uiHTML, "__TOKEN__", token))
	})
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		b := iconBytes(cfg)
		if b == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
	})
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Token") != token || !strings.HasPrefix(r.Host, "127.0.0.1") {
				http.Error(w, "forbidden", 403)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/api/info", guard(func(w http.ResponseWriter, r *http.Request) {
		info := map[string]any{"name": "Celestial RPG", "defaultPath": defaultMinecraftDir(), "ok": cfgErr == nil}
		if cfgErr == nil {
			info["ram"] = ramOptions(cfg)
		}
		if cfgErr != nil {
			info["problem"] = cfgErr.Error()
		} else {
			info["name"] = cfg.Name
			switch {
			case cfg.FolderID == "":
				info["ok"], info["problem"] = false, "Falta «carpetaDrive» en instalador.json (enlace o ID de la carpeta de Drive)."
			case cfg.APIKey == "" || strings.Contains(cfg.APIKey, "PON_AQUI"):
				info["ok"], info["problem"] = false, "Falta «apiKey» en instalador.json."
			}
		}
		writeJSON(w, 200, info)
	}))
	mux.HandleFunc("/api/state", guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, st.snapshot())
	}))
	mux.HandleFunc("/api/browse", guard(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Start string }
		json.NewDecoder(r.Body).Decode(&req)
		p, err := browseFolder(req.Start)
		if err != nil {
			writeJSON(w, 200, map[string]any{"path": "", "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"path": p})
	}))
	mux.HandleFunc("/api/start", guard(func(w http.ResponseWriter, r *http.Request) {
		if cfgErr != nil {
			writeJSON(w, 400, map[string]any{"error": cfgErr.Error()})
			return
		}
		var req struct {
			Path  string `json:"path"`
			Force bool   `json:"force"`
			RAM   int    `json:"ram"`
			Mode  string `json:"mode"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			writeJSON(w, 400, map[string]any{"error": "petición inválida"})
			return
		}
		root := filepath.Clean(strings.TrimSpace(req.Path))
		if err := validateRoot(root); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		if req.Mode != "update" && req.Mode != "uninstall" {
			req.Mode = "install"
		}
		if req.Mode == "install" && !req.Force && !looksLikeMinecraft(root) {
			writeJSON(w, 409, map[string]any{"confirm": "Esa carpeta no parece una carpeta .minecraft (no tiene mods, versions ni launcher_profiles.json). ¿Instalar ahí igualmente?"})
			return
		}
		st.mu.Lock()
		if st.Running {
			st.mu.Unlock()
			writeJSON(w, 409, map[string]any{"error": "ya hay una instalación en marcha"})
			return
		}
		st.Phase, st.Message, st.Error, st.Running = "listing", "", "", true
		st.TotalFiles, st.DoneFiles, st.Skipped, st.TotalBytes, st.Backup = 0, 0, 0, 0, ""
		st.Active, st.Log = nil, nil
		atomic.StoreInt64(&st.DoneBytes, 0)
		st.mu.Unlock()
		st.logf("Carpeta de Minecraft: %s", root)
		if req.Mode == "uninstall" {
			go uninstall(cfg, root)
		} else {
			go install(cfg, root, req.RAM, req.Mode)
		}
		writeJSON(w, 200, map[string]any{"started": true})
	}))
	mux.HandleFunc("/api/quit", guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"bye": true})
		go func() { time.Sleep(300 * time.Millisecond); os.Exit(0) }()
	}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("No puedo abrir el puerto local:", err)
		os.Exit(1)
	}
	u := "http://" + ln.Addr().String() + "/"
	fmt.Println("Instalador de Celestial RPG abierto en", u)
	fmt.Println("(Si no se abre el navegador, copia esa dirección en él. No cierres esta ventana mientras instalas.)")
	if os.Getenv("NOBROWSER") == "" {
		openBrowser(u)
	}
	if err := http.Serve(ln, mux); err != nil {
		fmt.Println(err)
	}
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		if openURL(u) {
			return
		}
		cmd = exec.Command("explorer.exe", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

// applyOptions deja el options.txt del jugador igual que el del modpack (teclas, vídeo, resource packs…).
// ConfiguredDefaults solo lo copia si no existe, así que aquí se sustituye; el anterior se guarda como copia.
// Del jugador se conservan solo los ajustes que dependen de su equipo (sonido y resolución).
func applyOptions(root string) {
	srcB, err := os.ReadFile(filepath.Join(root, "configureddefaults", "options.txt"))
	if err != nil || len(srcB) < 100 {
		return
	}
	dst := filepath.Join(root, "options.txt")
	cur, err := os.ReadFile(dst)
	if err != nil {
		if os.WriteFile(dst, srcB, 0o644) == nil {
			st.logf("options.txt creado con la configuración del modpack.")
		}
		return
	}
	bk := filepath.Join(root, "options.txt.antes-de-celestial-rpg")
	if st.Backup != "" {
		if fi, err := os.Stat(st.Backup); err == nil && fi.IsDir() {
			bk = filepath.Join(st.Backup, "options.txt")
		}
	}
	_ = os.WriteFile(bk, cur, 0o644)
	nl := "\n"
	if strings.Contains(string(srcB), "\r\n") {
		nl = "\r\n"
	}
	keep := map[string]string{}
	for _, ln := range strings.Split(strings.ReplaceAll(string(cur), "\r\n", "\n"), "\n") {
		for _, k := range []string{"soundDevice", "fullscreenResolution", "overrideWidth", "overrideHeight"} {
			if strings.HasPrefix(ln, k+":") {
				keep[k] = ln
			}
		}
	}
	lines := strings.Split(strings.ReplaceAll(string(srcB), "\r\n", "\n"), "\n")
	for i, ln := range lines {
		for k, v := range keep {
			if strings.HasPrefix(ln, k+":") {
				lines[i] = v
			}
		}
	}
	if err := os.WriteFile(dst, []byte(strings.Join(lines, nl)), 0o644); err != nil {
		st.logf("AVISO: no he podido actualizar options.txt: %v", err)
		return
	}
	st.logf("options.txt sustituido por el del modpack (el tuyo anterior se ha guardado como copia).")
}

// applyForcedFiles sustituye ajustes concretos que deben quedar iguales para todos (el minimapa de Diorama).
// Se parte de configureddefaults/<ruta>; el archivo anterior del jugador se guarda al lado como copia.
func applyForcedFiles(root string) {
	for _, rel := range []string{"diorama/config.json"} {
		src, err := os.ReadFile(filepath.Join(root, "configureddefaults", filepath.FromSlash(rel)))
		if err != nil || len(src) == 0 {
			continue
		}
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if cur, err := os.ReadFile(dst); err == nil {
			_ = os.WriteFile(dst+".antes-de-celestial-rpg", cur, 0o644)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			continue
		}
		if err := os.WriteFile(dst, src, 0o644); err != nil {
			st.logf("AVISO: no he podido actualizar %s: %v", rel, err)
			continue
		}
		st.logf("%s sustituido por el del modpack (si tenías uno, queda como copia).", rel)
	}
}

// ---------- NeoForge + icono del perfil ----------

// iconData devuelve el icono del perfil como data URI (o "" si no hay archivo válido).
func iconData(cfg *Config) string {
	name := strings.TrimSpace(cfg.Launcher.Icon)
	if name == "" {
		return ""
	}
	exe, _ := os.Executable()
	for _, p := range []string{filepath.Join(filepath.Dir(exe), name), name} {
		b, err := os.ReadFile(p)
		isPNG := len(b) >= 8 && string(b[1:4]) == "PNG"
		isICO := len(b) >= 8 && b[0] == 0 && b[1] == 0 && b[2] == 1 && b[3] == 0
		if err != nil || (!isPNG && !isICO) {
			continue
		}
		if isICO {
			return "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(b)
		}
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
	}
	st.logf("AVISO: no encuentro el icono «%s» junto al programa; uso el icono por defecto.", name)
	return ""
}

// iconBytes devuelve el PNG del icono (para la pestaña del navegador).
func iconBytes(cfg *Config) []byte {
	name := strings.TrimSpace(cfg.Launcher.Icon)
	if name == "" {
		return nil
	}
	exe, _ := os.Executable()
	for _, p := range []string{filepath.Join(filepath.Dir(exe), name), name} {
		if b, err := os.ReadFile(p); err == nil && len(b) > 8 && string(b[1:4]) == "PNG" {
			return b
		}
	}
	return nil
}

func javaMajor(java string) int {
	out, err := exec.Command(java, "-version").CombinedOutput()
	if err != nil {
		return 0
	}
	m := regexp.MustCompile(`version "(\d+)(?:\.(\d+))?`).FindStringSubmatch(string(out))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	if n == 1 && m[2] != "" {
		n, _ = strconv.Atoi(m[2])
	}
	return n
}

// findJava busca un Java 21 o superior: el del launcher de Minecraft o uno instalado.
func findJava(root string) string {
	var cands []string
	if p := os.Getenv("CELESTIAL_JAVA"); p != "" {
		cands = append(cands, p)
	}
	exeName := "java"
	if runtime.GOOS == "windows" {
		exeName = "java.exe"
	}
	var globs []string
	add := func(g string) { globs = append(globs, g) }
	add(filepath.Join(root, "runtime", "*", "*", "*", "bin", exeName))
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		add(filepath.Join(la, "Packages", "Microsoft.4297127D64EC6_8wekyb3d8bbwe", "LocalCache", "Local", "runtime", "*", "*", "*", "bin", exeName))
	}
	for _, pf := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if pf == "" {
			continue
		}
		add(filepath.Join(pf, "Minecraft Launcher", "runtime", "*", "*", "*", "bin", exeName))
		add(filepath.Join(pf, "Java", "*", "bin", exeName))
		add(filepath.Join(pf, "Eclipse Adoptium", "*", "bin", exeName))
		add(filepath.Join(pf, "Microsoft", "*", "bin", exeName))
		add(filepath.Join(pf, "Zulu", "*", "bin", exeName))
	}
	for _, g := range globs {
		m, _ := filepath.Glob(g)
		sort.Sort(sort.Reverse(sort.StringSlice(m)))
		cands = append(cands, m...)
	}
	if p, err := exec.LookPath("java"); err == nil {
		cands = append(cands, p)
	}
	for _, c := range cands {
		if javaMajor(c) >= 21 {
			return c
		}
	}
	return ""
}

// ensureNeoForge instala NeoForge con su instalador oficial si la versión del perfil no existe.
func ensureNeoForge(cfg *Config, root string) error {
	vid := strings.TrimSpace(cfg.Launcher.VersionID)
	if !strings.HasPrefix(vid, "neoforge-") {
		return nil
	}
	ver := strings.TrimPrefix(vid, "neoforge-")
	if _, err := os.Stat(filepath.Join(root, "versions", vid, vid+".json")); err == nil {
		st.logf("NeoForge %s ya está instalado.", ver)
		return nil
	}
	st.set(func(s *State) { s.Message = "Instalando NeoForge " + ver + " (puede tardar unos minutos)…" })
	java := findJava(root)
	if java == "" {
		return errors.New("no encuentro Java 21 en este equipo")
	}
	// El instalador de NeoForge exige que exista launcher_profiles.json.
	lp := filepath.Join(root, "launcher_profiles.json")
	if _, err := os.Stat(lp); err != nil {
		_ = os.WriteFile(lp, []byte(`{"profiles":{},"version":3}`), 0o644)
	}
	tmp, err := os.MkdirTemp("", "celestial-neoforge-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	jar := filepath.Join(tmp, "neoforge-"+ver+"-installer.jar")
	u := strings.TrimRight(cfg.MavenBase, "/") + "/releases/net/neoforged/neoforge/" + ver + "/neoforge-" + ver + "-installer.jar"
	st.logf("Descargando el instalador oficial de NeoForge %s…", ver)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("descargando NeoForge: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("descargando NeoForge: HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(jar)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("descargando NeoForge: %v", err)
	}
	f.Close()
	st.logf("Instalando NeoForge %s con %s…", ver, filepath.Base(filepath.Dir(filepath.Dir(java))))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel2()
	cmd := exec.CommandContext(ctx2, java, "-jar", jar, "--installClient", root)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			st.logf("  NeoForge: %s", l)
		}
	}
	if err != nil {
		return fmt.Errorf("el instalador de NeoForge ha fallado: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "versions", vid, vid+".json")); err != nil {
		return errors.New("el instalador terminó pero no aparece la versión " + vid)
	}
	st.logf("NeoForge %s instalado.", ver)
	return nil
}
