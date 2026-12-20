// Preparar Drive: genera, a partir de tu .minecraft, la carpeta lista para subir a Google Drive
// (paquetes .celestialpack que el instalador descomprime solo).
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/md5"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

//go:embed embed/configureddefaults embed/servers.dat
var emb embed.FS

// Los mods se reparten en este numero FIJO de paquetes segun una funcion del nombre del jar:
// cada mod cae siempre en el mismo paquete, asi cambiar/añadir/quitar uno solo cambia ese paquete.
const modBuckets = 24

// Fecha fija dentro de los zips: sin ella cada ejecucion cambia todos los paquetes aunque no hayas tocado nada.
var fixedTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

func bucketOf(name string) int {
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(name)))
	return int(h.Sum32() % modBuckets)
}

// Mods que sobran (versiones viejas duplicadas) y archivos que no deben viajar nunca.
var skipMods = map[string]bool{
	"easy_npc_config_ui-neoforge-1.21.1-7.15.0.jar": true, // se queda la 7.22.2 (igual que easy_npc)
	"quest_enhance-1.21.1-neoforge-3.13.jar":        true, // se queda la 3.21
	"desktop.ini":                                   true,
}

var skipResourcepacks = map[string]bool{
	"evilmmo-fuente.zip":        true,
	"evilmmo-fuente-jersey.zip": true,
	"evilmmo-fuente-pixel.zip":  true,
}

var reChunks = regexp.MustCompile(`(?i)^ftbchunks-world\.snbt$`) // el cliente (ftbchunks-client.snbt) SÍ viaja

type entry struct {
	src  string // ruta en disco ("" si viene del embed)
	emb  string // ruta en el embed
	name string // ruta dentro del zip (siempre con /)
	size int64
	data []byte // contenido en memoria (si no viene de disco ni del embed)
}

func main() {
	mc := flag.String("mc", "", "carpeta .minecraft (por defecto %APPDATA%\\.minecraft)")
	out := flag.String("out", "", "carpeta de salida (por defecto Escritorio\\Celestial Drive)")
	nopause := flag.Bool("nopause", false, "no esperar Enter al final")
	flag.Parse()
	code := run(*mc, *out)
	if !*nopause {
		fmt.Print("\nPulsa Enter para cerrar…")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
	os.Exit(code)
}

func desktop() string {
	home, _ := os.UserHomeDir()
	for _, p := range []string{filepath.Join(home, "Desktop"), filepath.Join(home, "Escritorio"), filepath.Join(home, "OneDrive", "Desktop"), filepath.Join(home, "OneDrive", "Escritorio")} {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return p
		}
	}
	return home
}

func run(mc, out string) int {
	fmt.Println("=== Preparar Drive · Celestial RPG ===")
	if mc == "" {
		if runtime.GOOS == "windows" {
			mc = filepath.Join(os.Getenv("APPDATA"), ".minecraft")
		} else {
			home, _ := os.UserHomeDir()
			mc = filepath.Join(home, ".minecraft")
		}
	}
	if fi, err := os.Stat(filepath.Join(mc, "mods")); err != nil || !fi.IsDir() {
		fmt.Println("ERROR: no encuentro la carpeta mods en", mc)
		return 1
	}
	if out == "" {
		out = filepath.Join(desktop(), "Celestial Drive")
	}
	fmt.Println("Leyendo:  ", mc)
	fmt.Println("Saliendo: ", out)
	if err := os.MkdirAll(out, 0o755); err != nil {
		fmt.Println("ERROR:", err)
		return 1
	}
	// limpiar lo que dejó una ejecución anterior (solo nuestros archivos)
	old, _ := filepath.Glob(filepath.Join(out, "*.celestialpack"))
	for _, f := range old {
		os.Remove(f)
	}
	os.Remove(filepath.Join(out, "servers.dat"))
	os.Remove(filepath.Join(out, "LEEME-SUBIR.txt"))

	var total int64
	var files []string
	add := func(name string, es []entry) bool {
		if len(es) == 0 {
			fmt.Printf("  (vacío, se omite) %s\n", name)
			return true
		}
		p := filepath.Join(out, name)
		if err := writePack(p, mc, es); err != nil {
			fmt.Println("ERROR haciendo", name, ":", err)
			return false
		}
		fi, _ := os.Stat(p)
		total += fi.Size()
		files = append(files, name)
		fmt.Printf("  OK  %-32s %4d archivos  %7.1f MB\n", name, len(es), float64(fi.Size())/1e6)
		return true
	}

	// 1) mods en partes
	fmt.Println("\nEmpaquetando…")
	mods, err := collect(mc, "mods", func(rel string, d fs.DirEntry) bool {
		if strings.Contains(rel, "/") {
			return true // solo jars sueltos en mods/ (sin subcarpetas)
		}
		low := strings.ToLower(rel)
		return skipMods[rel] || skipMods[low] || !strings.HasSuffix(low, ".jar") || strings.HasSuffix(low, ".celestial-bak") || strings.HasSuffix(low, ".bak")
	})
	if err != nil {
		fmt.Println("ERROR:", err)
		return 1
	}
	buckets := make([][]entry, modBuckets)
	for _, e := range mods { // mods ya viene ordenado por nombre
		b := bucketOf(strings.TrimPrefix(e.name, "mods/"))
		buckets[b] = append(buckets[b], e)
	}
	for i, p := range buckets {
		if len(p) == 0 {
			continue
		}
		if !add(fmt.Sprintf("mods.%d.celestialpack", i+1), p) {
			return 1
		}
	}

	// 2) carpetas normales
	simple := []struct {
		dir  string
		skip func(rel string, d fs.DirEntry) bool
	}{
		{"config", func(rel string, d fs.DirEntry) bool {
			base := strings.ToLower(filepath.Base(rel))
			return strings.HasSuffix(base, ".bak") || strings.HasSuffix(base, ".celestial-bak") || reChunks.MatchString(base) ||
				base == "ftbteams-server.snbt" || (base == "iris.properties" && !strings.Contains(rel, "/"))
		}},
		{"kubejs", func(rel string, d fs.DirEntry) bool {
			low := strings.ToLower(rel)
			return low == "logs" || strings.HasPrefix(low, "logs/") || low == "exported" || strings.HasPrefix(low, "exported/") || strings.HasSuffix(low, ".bak")
		}},
		{"defaultconfigs", func(rel string, d fs.DirEntry) bool { return strings.HasSuffix(strings.ToLower(rel), ".bak") }},
		{"resourcepacks", func(rel string, d fs.DirEntry) bool {
			first := strings.ToLower(strings.SplitN(rel, "/", 2)[0])
			if skipResourcepacks[first] {
				return true
			}
			return !strings.Contains(rel, "/") && !strings.HasSuffix(first, ".zip") && first != "misgifspack" // zips sueltos + MisGifsPack (carpeta, sin comprimir)
		}},
		{"shaderpacks", func(rel string, d fs.DirEntry) bool {
			low := strings.ToLower(rel)
			if strings.Contains(low, "/") || strings.HasPrefix(low, "_0euphoria") {
				return true
			}
			return !(strings.HasSuffix(low, ".zip") || strings.HasSuffix(low, ".txt"))
		}},
	}
	for _, s := range simple {
		es, err := collect(mc, s.dir, s.skip)
		if err != nil {
			fmt.Printf("  (no existe %s, se omite)\n", s.dir)
			continue
		}
		if !add(s.dir+".celestialpack", es) {
			return 1
		}
	}

	// 3) configureddefaults desde el programa
	var ce []entry
	fs.WalkDir(emb, "embed/configureddefaults", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, _ := d.Info()
		ce = append(ce, entry{emb: p, name: strings.TrimPrefix(p, "embed/"), size: info.Size()})
		return nil
	})
	sort.Slice(ce, func(a, b int) bool { return ce[a].name < ce[b].name })
	// options.txt: se reparte TU options.txt actual entero (teclas, vídeo, packs…), sin datos personales
	if cur, err := os.ReadFile(filepath.Join(mc, "options.txt")); err == nil && len(cur) > 100 {
		nl := "\n"
		if strings.Contains(string(cur), "\r\n") {
			nl = "\r\n"
		}
		ls := strings.Split(strings.ReplaceAll(string(cur), "\r\n", "\n"), "\n")
		for j, l := range ls {
			if strings.HasPrefix(l, "lastServer:") {
				ls[j] = "lastServer:104.204.217.201:25565" // no se filtra ningún otro servidor tuyo
			}
		}
		for i := range ce {
			if ce[i].name == "configureddefaults/options.txt" {
				ce[i].data = []byte(strings.Join(ls, nl))
				ce[i].size = int64(len(ce[i].data))
			}
		}
		fmt.Println("  (options.txt tomado de tu Minecraft actual)")
	} else {
		fmt.Println("  AVISO: no he encontrado tu options.txt; se usa el de ejemplo (puede estar desfasado)")
	}
	if !add("configureddefaults.celestialpack", ce) {
		return 1
	}

	// 4) servers.dat suelto (solo la entrada «Celestial RPG»; nunca tu lista)
	b, _ := emb.ReadFile("embed/servers.dat")
	if err := os.WriteFile(filepath.Join(out, "servers.dat"), b, 0o644); err != nil {
		fmt.Println("ERROR:", err)
		return 1
	}
	files = append(files, "servers.dat")
	fmt.Printf("  OK  %-32s (lista de servidores limpia)\n", "servers.dat")

	readme := "SUBE A GOOGLE DRIVE LOS ARCHIVOS .celestialpack Y servers.dat DE ESTA CARPETA\r\n" +
		"(sueltos en la carpeta compartida, sin meterlos dentro de otra carpeta).\r\n\r\n" +
		"Primera vez con este programa: sube todo y borra de Drive los .celestialpack viejos.\r\n" +
		"Las siguientes veces: el programa te dice por pantalla que paquetes SUBIR (nuevos o\r\n" +
		"cambiados) y cuales BORRAR de Drive. Los demas no hace falta tocarlos: al ser identicos,\r\n" +
		"a los jugadores no se les vuelve a descargar.\r\n" +
		"Cuando subas un archivo con el mismo nombre, sustituye el de Drive (no lo dejes duplicado).\r\n"
	os.WriteFile(filepath.Join(out, "LEEME-SUBIR.txt"), []byte(readme), 0o644)

	reportChanges(out, files)

	fmt.Printf("\nListo: %d archivos en la carpeta, %.2f GB en total.\n", len(files), float64(total)/1e9)
	fmt.Println("Carpeta:", out)
	fmt.Println("Sube a Drive solo lo que aparece arriba como NUEVO/CAMBIADO (y borra lo que dice BORRAR).")
	fmt.Println("La primera vez que uses este programa, sube y sustituye todo.")
	return 0
}

// collect lista los archivos de <mc>/<dir> (rutas relativas con /), saltando lo que skip marque.
func collect(mc, dir string, skip func(rel string, d fs.DirEntry) bool) ([]entry, error) {
	root := filepath.Join(mc, dir)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("no existe %s", root)
	}
	var es []entry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if skip(rel, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		es = append(es, entry{src: p, name: dir + "/" + rel, size: info.Size()})
		return nil
	})
	sort.Slice(es, func(a, b int) bool { return es[a].name < es[b].name })
	return es, err
}

var stored = map[string]bool{".jar": true, ".zip": true, ".png": true, ".ogg": true, ".mp3": true, ".mp4": true, ".webm": true, ".gif": true, ".jpg": true, ".jpeg": true, ".dat": true}

func writePack(path, mc string, es []entry) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	for _, e := range es {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: fixedTime}
		if stored[strings.ToLower(filepath.Ext(e.name))] {
			h.Method = zip.Store
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			f.Close()
			return err
		}
		var r io.ReadCloser
		if e.data != nil {
			r = io.NopCloser(bytes.NewReader(e.data))
		} else if e.emb != "" {
			r, err = emb.Open(e.emb)
		} else {
			r, err = os.Open(e.src)
		}
		if err != nil {
			f.Close()
			return fmt.Errorf("%s: %v", e.name, err)
		}
		_, err = io.Copy(w, r)
		r.Close()
		if err != nil {
			f.Close()
			return fmt.Errorf("%s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// reportChanges compara los paquetes de esta ejecucion con los de la anterior (.estado-paquetes.json)
// y dice cuales hay que subir a Drive y cuales borrar.
func reportChanges(out string, names []string) {
	cur := map[string]string{}
	for _, n := range names {
		if !strings.HasSuffix(strings.ToLower(n), ".celestialpack") && n != "servers.dat" {
			continue
		}
		f, err := os.Open(filepath.Join(out, n))
		if err != nil {
			continue
		}
		h := md5.New()
		io.Copy(h, f)
		f.Close()
		cur[n] = fmt.Sprintf("%x", h.Sum(nil))
	}
	statePath := filepath.Join(out, ".estado-paquetes.json")
	prev := map[string]string{}
	first := true
	if b, err := os.ReadFile(statePath); err == nil && json.Unmarshal(b, &prev) == nil {
		first = false
	}
	fmt.Println("\nCAMBIOS desde la última vez:")
	if first {
		fmt.Println("  (primera ejecución con este programa: sube todo)")
	} else {
		var up, del []string
		for n, m := range cur {
			if old, ok := prev[n]; !ok {
				up = append(up, n+"  (NUEVO)")
			} else if old != m {
				up = append(up, n+"  (CAMBIADO)")
			}
		}
		for n := range prev {
			if _, ok := cur[n]; !ok {
				del = append(del, n)
			}
		}
		sort.Strings(up)
		sort.Strings(del)
		if len(up) == 0 && len(del) == 0 {
			fmt.Println("  Nada ha cambiado: no hay que subir nada.")
		}
		for _, n := range up {
			fmt.Println("  SUBIR   ", n)
		}
		for _, n := range del {
			fmt.Println("  BORRAR de Drive:", n)
		}
	}
	if b, err := json.MarshalIndent(cur, "", "  "); err == nil {
		os.WriteFile(statePath, b, 0o644)
	}
}
