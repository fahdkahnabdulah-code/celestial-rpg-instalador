# Celestial RPG · instalador

Instalador de código abierto para el modpack **Celestial RPG** (NeoForge 1.21.1, Java 21).
Descarga los archivos del modpack desde una carpeta pública de Google Drive y los deja en tu
carpeta de Minecraft. Está en este repositorio para que cualquiera pueda comprobar qué hace.

## Qué hace

1. Abre una página local (`http://127.0.0.1:<puerto>`, solo accesible desde tu equipo) en tu navegador.
2. Lee la lista de archivos de la carpeta de Drive (API de Google Drive, solo lectura) y descarga
   los paquetes `.celestialpack` (zips con mods, config, kubejs…), comprobando su MD5.
3. Antes de reemplazar nada, aparta lo antiguo a una carpeta `Antes de Celestial RPG (FECHA)`
   dentro de `.minecraft`. Tus mundos (`saves`), cuentas y capturas no se tocan.
4. Si falta NeoForge, descarga su instalador oficial (maven de NeoForged) y lo ejecuta con Java.
5. Crea el perfil «Celestial RPG» en `launcher_profiles.json` (guarda copia `.celestial-bak`).

**Actualizar** vuelve a comparar con Drive y solo baja los paquetes que han cambiado.
**Desinstalar** borra lo que instaló y restaura lo que había antes.

## Qué NO hace

- No pide ni guarda contraseñas ni cuentas de Minecraft.
- No se conecta a ningún sitio que no sea Google Drive, NeoForged y tu propio equipo.
- No usa PowerShell para nada normal (el selector de carpetas y la apertura del navegador usan
  la API nativa de Windows; PowerShell solo es un plan B si el selector nativo fallase).
- No se instala como servicio ni deja nada en segundo plano.

## Windows avisa («protegió su PC»)

El `.exe` no está firmado con certificado de pago, así que SmartScreen lo marca como
«editor desconocido». Pulsa *Más información → Ejecutar de todas formas*. Puedes comprobar
el SHA-256 del `.exe` con el de la página de *Releases*, o compilarlo tú mismo:

```
cd instalador
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui" -o "Instalar Celestial RPG.exe" .
```

## Configuración

Junto al `.exe` va `instalador.json` (ver `instalador/instalador.example.json`). La clave es una
API key de Google de **solo lectura** para una carpeta pública de Drive; conviene restringirla a
la API de Drive en Google Cloud.

## Preparar Drive (para quien sube el modpack)

`preparar-drive/` empaqueta tu `.minecraft` en paquetes `.celestialpack` **reproducibles**
(mismos archivos ⇒ mismos bytes) y te dice cuáles hay que subir a Drive o borrar. Los mods se
reparten por nombre en 24 grupos, así que un mod nuevo toca solo 1–2 paquetes.

## Licencia

MIT. El modpack y sus mods tienen sus propias licencias; este repositorio solo contiene el instalador.
