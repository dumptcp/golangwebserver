# Golang Web Server

A fast static file server written in Golang ([Fiber v3](https://gofiber.io)). It runs behind Cloudflare, which adds HTTPS for your visitors. Run one command, and your site is live.

**Benchmark:** 85,691 requests per second on one processor core (home page with Brotli, 256 connections). See [Benchmarks](#benchmarks).

---

## Step 1 — Install

Run this on your server:

```bash
curl -fsSL https://raw.githubusercontent.com/dumptcp/golangwebserver/main/install.sh | sudo sh
```

It builds the server from source, which takes a few minutes, makes a folder for your website, and starts the server. The server also starts again after every reboot. When it's done, it prints where your website folder is: `/root/www` if you are logged in as root, or `www` in your own home folder (like `/home/ubuntu/www`) if you are not.

To check, run:

```bash
curl -s http://127.0.0.1/ | head
```

You should see a test page that says `It works`.

- It works on Linux with Intel, AMD, or ARM processors. That means any Linux that uses systemd, which is nearly all of them: Ubuntu, Debian, Fedora, Rocky, Arch, and others. On one that doesn't, such as Alpine, it installs the program and tells you how to start it.
- If a command says `sudo: command not found`, you are already root: run it without `sudo`.
- If it says `curl: command not found`, run `sudo apt install -y curl` first.
- Want your website in another folder? Name it when you install: `curl -fsSL https://raw.githubusercontent.com/dumptcp/golangwebserver/main/install.sh | sudo ROOT=/srv/mysite sh`.
- The installer is a short script you can read first: [install.sh](install.sh). To build by hand, see [Build it yourself](#build-it-yourself).

---

## Step 2 — Add your website files

Your website goes in the folder from Step 1, and the home page must be `index.html`:

```
/root/www/
├── index.html
├── style.css
└── about/
    └── index.html
```

Upload your files into it, for example with FileZilla or WinSCP. Log in with the same user you used in Step 1. Then tell the server to read them:

```bash
sudo systemctl reload webserver
```

Do this every time you change your website. Visitors don't notice it: the server keeps answering while it reads your files, and only the files that changed are compressed again.

---

## Step 3 — Set up Cloudflare

This server is made to sit behind Cloudflare. In your Cloudflare dashboard:

1. **DNS:** point your domain at your server's IP address and leave the record **Proxied** (orange cloud).
2. **SSL/TLS → Overview:** set the encryption mode to **Flexible**.
3. **SSL/TLS → Edge Certificates:** turn on **Always Use HTTPS**, so visitors who type `http://` are moved to `https://`.

Flexible is required. This server speaks plain HTTP on port 80, and Cloudflare adds HTTPS for your visitors. With **Full** or **Full (strict)**, Cloudflare tries to reach your server over HTTPS and your visitors get an error page.

Visitors can now open `https://yourdomain`.

Optional: Cloudflare doesn't keep copies of your pages on its own. To let it keep them as long as browsers do, add a Cache Rule (Caching → Cache Rules) set to **Eligible for cache**, with Edge TTL **Use cache-control header if present** and Browser TTL **Respect origin**.

---

## Step 4 — Open the firewall for Cloudflare

> ⚠️ **Warning:** this firewall lets **only Cloudflare** reach your website, so finish Step 3 first. Everything else coming in is blocked, except SSH.

Download the firewall file:

```bash
curl -fsSLo ~/cloudflare.conf https://raw.githubusercontent.com/dumptcp/golangwebserver/main/cloudflare.conf
```

Check which port your SSH uses. It's the number after the colon, usually `22`:

```bash
sudo ss -ltnp | grep sshd
```

If it isn't `22`, open the firewall file and change `SSH_PORT` at the top. Leave `WEB_PORT` at 80.

```bash
nano ~/cloudflare.conf
```

> ⚠️ **Warning:** a wrong `SSH_PORT` locks you out of your server. After loading the firewall, open a second SSH window and make sure you can log in before you close the first one.

Load the firewall. These commands are for Ubuntu and Debian:

```bash
sudo apt install -y nftables
```

```bash
sudo nft -f ~/cloudflare.conf
```

Verify it's active:

```bash
sudo nft list table inet webfw
```

The rules are gone after a reboot unless you save them. To keep them:

```bash
sudo cp ~/cloudflare.conf /etc/nftables.conf
```

```bash
sudo systemctl enable nftables
```

---

## Everyday commands

| To | Run |
|---|---|
| Read your website again (after you change it) | `sudo systemctl reload webserver` |
| Restart (after you change a setting) | `sudo systemctl restart webserver` |
| Stop | `sudo systemctl stop webserver` |
| See what it printed | `sudo journalctl -u webserver -n 50` |

To update to the newest version, run the command from Step 1 again. It keeps your website and your settings.

To remove the server, run this. Your website folder stays:

```bash
curl -fsSL https://raw.githubusercontent.com/dumptcp/golangwebserver/main/install.sh | sudo sh -s -- uninstall
```

---

## Pick a version

The server has 8 versions. They differ in how long browsers keep your files, and in whether the server compresses files itself. It runs `cache-all`, the recommended one, unless you pick another one with `MODE`. Open the service file:

```bash
sudo nano /etc/systemd/system/webserver.service
```

Add the line `Environment=MODE=cache-1-minute` under `[Service]`, save, then run:

```bash
sudo systemctl daemon-reload && sudo systemctl restart webserver
```

| MODE | Compression | HTML cache | Asset cache | Best for |
|---|---|---|---|---|
| `cache-all` | ✅ Yes | 5 minutes | 1 hour, or 1 year for versioned links | **Recommended.** Most sites |
| `cache-1-minute` | ✅ Yes | 1 minute | 1 hour, or 1 year for versioned links | Blogs and news, pages that change daily |
| `cache-assets-only` | ✅ Yes | Checked every visit | 1 hour, or 1 year for versioned links | Pages that must always be fresh |
| `no-cache+compression` | ✅ Yes | None | None | Testing, with compression |
| `no-cache` | ❌ No | None | None | Testing and debugging |
| `cache-all-no-compression` | ❌ No | 5 minutes | 1 hour, or 1 year for versioned links | Let Cloudflare compress, less CPU |
| `cache-1-minute-no-compression` | ❌ No | 1 minute | 1 hour, or 1 year for versioned links | Frequent edits, less CPU |
| `cache-assets-only-no-compression` | ❌ No | Checked every visit | 1 hour, or 1 year for versioned links | Always-fresh pages, less CPU |

**Legend:**
- **Compression ✅** = the server keeps Brotli and gzip copies of your text files (HTML, CSS, JavaScript, JSON, SVG) and sends each visitor the smallest one their browser can read. Every browser can read gzip. Pictures, video, and zip files are sent as they are.
- **Compression ❌** = every file is sent as it is, and Cloudflare compresses text for your visitors. Startup uses less CPU.
- **HTML cache** = how long browsers keep your pages. `cache-all` also lets an old page show for one more minute while the new one loads, or for up to a day if your server is down.
- **Asset cache** = how long browsers keep pictures, CSS, JavaScript, and fonts: 1 hour, and they ask the server again after that (a quick `304 Not Modified` when nothing changed). A link that carries the file's version, such as `style.css?v=<version>`, or a file name with a build hash in it, such as `app.3f2a9c1b.js`, is kept for 1 year. The version must be the strong ETag of the uncompressed (identity) response, without the quotes (look at that response's `etag` header). The compressed copies have weak `W/"...-br"` and `W/"...-gz"` ETags that will not match. A link with any other `?v=` value keeps the 1 hour.
- **Checked every visit** = the browser asks each time, and the server answers with a quick `304 Not Modified` when nothing changed.
- **Video and audio** = every version supports seeking, which Safari on iPhone, iPad, and Mac needs to play them.

---

## Notes + Tips and Tricks

- This is a **static** server. It serves HTML, CSS, JS, images, video, and other files. It does **not** run PHP, Python, or other server-side code. A form that sends data to it gets `405 Method Not Allowed`.
- Files are read at startup and on every reload. After changing anything in your website folder, run `sudo systemctl reload webserver`. For a moment, a reload needs memory for the changed files twice.
- Changed a CSS file, script, or picture, but visitors still see the old one? They are kept for an hour (a year for versioned links). Link to the new version (`style.css?v=<new etag>`) or give the file a new name, and purge Cloudflare (Caching → Configuration → Purge Everything) if you don't want to wait.
- `/about` and `/about/` both open `about/index.html`.
- For your own "page not found" page, put a `404.html` in your website folder. Start the links inside it with `/` (for example `/style.css`).
- Names that start with a dot (`.env`, `.git`) are never served. The `.well-known` folder is.
- Fonts, scripts, analytics, and embeds such as YouTube work from any `https://` address. To change the content security policy, set `CSP` in the service file: `CSP=strict` allows only your own files (no inline scripts or styles, no other sites), `CSP=off` sends none, and any other value is sent as it is. A site that runs WebAssembly needs `'wasm-unsafe-eval'` in `script-src`, so give it a full policy.
- Files over 2 MB are read from disk instead of memory. Video and audio still play and seek.
- A big website? Startup uses every processor core to read and compress your files, so even thousands of pages load in a few seconds. The strongest compression is done afterwards, in the background, while your site is already online. Requests are served from one process, and Go runs them on every core it is given (`GOMAXPROCS`, which follows the machine unless you set it). One process per core was measured and not kept: it used several times the memory, reload would not reach the workers, and it was not reliably faster.
- Set this server up by hand with the older instructions? Run the command from Step 1 once. It keeps your website, your service file, and your settings, and it makes `sudo systemctl reload webserver` work.
- Out of memory? Give it a smaller cache with `CACHE_MEMORY=128M`. See [Settings](#settings).
- `the port is in use`? Another web server has port 80. Stop it with `sudo systemctl disable --now nginx` (or `apache2`), then run `sudo systemctl restart webserver`.
- No Cloudflare yet? Your site already answers at `http://` and your server's IP address. Cloudflare is what adds HTTPS.
- Can't reach your site from outside? On a cloud server (AWS, Oracle, Google, Azure), also allow port 80 in the provider's own firewall settings. On Fedora, Rocky, and others with firewalld, open it with `sudo firewall-cmd --permanent --add-service=http && sudo firewall-cmd --reload`.
- To remove the firewall: `sudo nft delete table inet webfw`.

---

## Settings

Most sites need none of these. To use one, open the service file with `sudo nano /etc/systemd/system/webserver.service`, add a line such as `Environment=CACHE_MEMORY=512M` under `[Service]`, then run `sudo systemctl daemon-reload && sudo systemctl restart webserver`.

| Setting | Default | What it does |
|---|---|---|
| `MODE` | `cache-all` | Which version runs. See [Pick a version](#pick-a-version) |
| `ROOT` | `/root/www` | The folder with your website. The installer sets this for you. To move your website, change the `ROOT` line in the service file |
| `PORT` | `80` | The port it listens on. Ports under 1024 need root |
| `CACHE_MEMORY` | ¼ of RAM | Memory for your files and their compressed copies, like `256M` or `1G`. Files that don't fit are read from disk |
| `MAX_IN_MEMORY` | `2097152` (2 MB) | Files bigger than this many bytes are always read from disk |
| `MAX_CONNECTIONS` | no limit | Connections served at once. Extra ones get `503 Service Unavailable` |
| `MAX_CONNECTIONS_PER_IP` | `0` (no limit) | Connections one address may hold at once. `0` means no limit. Extra ones get `503 Service Unavailable`. Behind Cloudflare every visitor arrives from Cloudflare's addresses, so a low value would limit all visitors together; connections from the same machine (127.0.0.1) are never limited |
| `CSP` | built in | `strict`, `off`, or your own policy. See [Notes](#notes--tips-and-tricks) |
| `KEEP_ALIVE` | `120` | Seconds an idle connection stays open. A connection is also closed after 100,000 requests |
| `GOMEMLIMIT` | ½ of RAM | Go's memory limit, like `1GiB` |
| `GOMAXPROCS` | every core | How many cores Go uses for requests |

---

## Build it yourself

Step 1 already builds from source. Use this when you want to change the code. Get your own copy (this needs git: `sudo apt install -y git`) and run the installer inside it:

```bash
cd ~ && git clone https://github.com/dumptcp/golangwebserver.git
```

```bash
cd ~/golangwebserver && sudo sh install.sh
```

Inside a copy, the installer builds that copy and then sets everything up as in Step 1. The build takes a minute or two. It fetches Go for the build and removes it again when it's done. After you change the code, or after `git pull`, run `sudo sh install.sh` again.

To build by hand, install Go from [go.dev/dl](https://go.dev/dl/) and run:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o webserver .
```

This makes a program named `webserver` in the folder. The first build downloads what it needs, and it may also download the Go version listed in `go.mod`. That's normal. To try it without root on another port:

```bash
ROOT=/path/to/your/site PORT=8080 ./webserver
```

It's ready when it prints `listening on :8080`. After you change the website, run `kill -HUP $(pidof webserver)` in a second window to make it read the files again (`kill -USR1` does the same). On most x86-64 server CPUs from 2015 or newer, you can put `GOAMD64=v3` in front of the build command to use newer CPU instructions. If the program then won't start, build again without it.

---

## Benchmarks

Requests per second for each server running `cache-all`, on the same machine (higher is better):

| Test | [rawrust](https://github.com/dumptcp/rawrustwebserver) | [actix](https://github.com/dumptcp/rustwebserver) | golang (this server) |
|---|---:|---:|---:|
| Home page with Brotli, 256 connections | **160,891** | 107,159 | 85,691 |
| Home page uncompressed, 256 connections | **158,783** | 104,995 | 84,257 |
| Home page with Brotli, 4,096 connections | **134,575** | 87,960 | 72,944 |

- **Response time** (home page with Brotli, 256 connections): half of all responses came back within 1.57 ms (rawrust), 2.37 ms (actix), and 2.96 ms (golang), and 99% within 2.83, 3.95, and 4.92 ms.
- **Memory:** 5.1, 9.5, and 15.6 MB at 256 connections, and 10.7, 77.7, and 37.4 MB at 4,096 connections.
- rawrust is a Rust server with no framework, and actix is the [Rust version](https://github.com/dumptcp/rustwebserver) of this server.

**How it was measured:** on Dec 15, 2026, on one cloud virtual machine (Intel Xeon at 2.1 GHz, 4 cores, 15 GiB RAM, Ubuntu 24.04). Each web server ran alone on 1 core with no logging, serving the same 7-file site over 127.0.0.1, and the load tool ([oha](https://github.com/hatoo/oha) 1.17.0) ran on the other 3 cores. The programs were built from source. The home page is 14,058 bytes, or 3,031 bytes with Brotli. Each 256-connection number is the median of three 10-second runs after a 3-second warm-up. The 4,096-connection numbers come from one 10-second run. Your numbers will differ: a server with more cores answers more, and a real server has a network and Cloudflare in between.

---

## License

MIT — see [LICENSE](LICENSE).
