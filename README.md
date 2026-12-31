# dwforum

A minimalist forum to run as an **onion service (Tor)**, made to need almost no maintenance.

- **Zero JavaScript**: works in Tor Browser at the "Safest" security level. The CSP blocks any script.
- **No external requests**: no CDN, fonts or analytics. No IP is logged (behind Tor there are none).
- **The forum's container has no network** (`network_mode: none`). Tor talks to it through a Unix socket, so not even a bug in the app can leak the server's IP.
- **Made for Tor's latency** (each round trip costs ~0.85 s): one request per page (the CSS comes inside it), gzipped HTML, connections kept for 120 s and "back" without the network. Details and the Tor configuration in [docs/tor.md](docs/tor.md).
- A single static Go binary + SQLite, in a distroless image (no shell), read-only, without capabilities.
- Accounts without e-mail, sessions with hashed tokens, CSRF protection on every form, bcrypt, a minimum interval between posts and a limit on sign-ups. The limits on logins, sign-ups, searches and pages (30 at once, then 2 a second) apply per Tor circuit (Tor tells the forum the circuit's ID), so one visitor cannot block access for the others. Each account also accepts 30 wrong passwords in a row, then one per second (faster than a single circuit can try); a right password clears the count.
- **Conversation:** quoting posts (`>>12` becomes a link and notifies the author), simple formatting (bold, italic, code, spoiler, quote), preview, editing and deleting your own posts, 👍 / 👎 / 🤔 votes and polls.
- **Navigation:** recent threads, an unread mark that leads to the first new post, a direct link to the last post, pinned threads, sections grouped by category and a search that ignores accents.
- **People:** notices of quotes and replies, a profile with bio and signature, changing your own password, reports and moderators per section.
- Moderation: optional two-step login for admins (TOTP), create/delete sections, delete posts/threads, lock threads, ban (with the option of deleting all of the user's content).

## Getting started (on the server)

Requirements: Linux with Docker and the Compose plugin. On Debian/Ubuntu, also turn on the system's automatic updates (`apt install unattended-upgrades`).

### First: downloads through Tor

GitHub and its registry record who downloads this repository and its images, and few servers do. So that your server's IP is not on that list, make its downloads go through Tor **before** the first one. This Tor is the system's own, apart from the forum's:

```sh
sudo apt install tor                                        # SOCKS proxy on 127.0.0.1:9050
sudo git config --system http.proxy socks5h://127.0.0.1:9050
sudo nano /etc/docker/daemon.json                           # add the "proxies" below
sudo systemctl restart docker                               # restarts the containers
docker info | grep -i proxy                                 # must show the two addresses
```

```json
{ "proxies": { "http-proxy": "socks5://127.0.0.1:9050", "https-proxy": "socks5://127.0.0.1:9050" } }
```

This covers `git` and the images. It does not cover what a build downloads (Alpine packages, Go modules), so on a server prefer the ready-made images. If you skip this step, the server's IP is recorded.

### The simplest way

To try it out or to run a small forum. In an empty folder named `dwforum`, save this as `docker-compose.yml` (images for `amd64`):

```yaml
services:
  forum:
    image: ghcr.io/arcoverdepedro/dwforum:latest
    restart: unless-stopped
    network_mode: none          # no internet: only Tor talks to the forum
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 1g
    pids_limit: 256
    logging: &logging
      driver: local
      options: { max-size: "5m", max-file: "2" }
    environment:
      FORUM_TITLE: My Forum
      SUPERUSER: admin
      SUPERPASS: change-me-now   # 10 to 72 characters, no $
      FORUM_REGISTRATION_CODE: change-me   # invitation code, 10 characters or more, no $
    volumes:
      - forum-data:/data
      - forum-sock:/run/forum

  tor:
    image: ghcr.io/arcoverdepedro/dwforum-tor:latest
    restart: unless-stopped
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 1g
    pids_limit: 256
    logging: *logging
    depends_on:
      - forum
    volumes:
      - tor-data:/var/lib/tor   # holds the key of the .onion address
      - forum-sock:/run/forum

volumes:
  forum-data:
  forum-sock:
  tor-data:
```

Change the password **before** starting: the admin is created the first time, and changing the file later does not change their password. Change the invitation code too (`openssl rand -hex 16` makes a good one): sign-up asks for it, so only the people you give it to can create accounts. The forum does not start with either example.

```sh
docker compose up -d
docker compose logs tor | grep onion             # your .onion address (if it does not show, wait and repeat)
docker compose pull && docker compose up -d      # update: at least once a month
```

`docker compose down` stops the forum without losing anything. **Never use `down -v`:** it deletes the posts and the `.onion` key. There is no automatic backup (see [Backups](#backups-the-only-thing-you-need-to-keep)). For a real server, prefer one of the options below, which keep the password in a separate file.

### With the ready-made images

It needs only one file; nothing is compiled on the server (images for `amd64`):

```sh
sudo mkdir -p /opt/dwforum && cd /opt/dwforum
sudo curl --socks5-hostname 127.0.0.1:9050 -fsSLO https://raw.githubusercontent.com/ArcoverdePedro/dwforum/main/docker-compose.yml
printf 'SUPERUSER=admin\nSUPERPASS=change-this-password\nFORUM_REGISTRATION_CODE=%s\n' "$(openssl rand -hex 16)" | sudo tee .env >/dev/null && sudo chmod 600 .env && sudo nano .env
sudo docker compose pull && sudo docker compose up -d
sudo docker compose logs tor | grep onion                      # your .onion address
```

`FORUM_REGISTRATION_CODE` comes out random: it is the invitation code that sign-up asks for, to give to whoever you want in the forum.

There are two images, because the forum has no network and only Tor talks to it: `ghcr.io/arcoverdepedro/dwforum` and `ghcr.io/arcoverdepedro/dwforum-tor`. Downloading them is anonymous, with no account or token. This way has no automatic backup: to get one, use the clone of the repository (below) with `FORUM_USE_IMAGES=true` in `.env`.

### Building from source

```sh
sudo git clone https://github.com/ArcoverdePedro/dwforum.git /opt/dwforum
cd /opt/dwforum
sudo cp .env.example .env && sudo chmod 600 .env && sudo nano .env               # set SUPERUSER, SUPERPASS (admin) and FORUM_REGISTRATION_CODE
sudo docker compose up -d --build                           # builds and starts (a few minutes the 1st time)
sudo docker compose logs tor | grep onion                      # your .onion address

# Daily rebuild (backup + new Alpine/Tor packages + restart). Does not talk to GitHub.
sudo cp deploy/forum-update.service deploy/forum-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now forum-update.timer
```

The `.onion` address is created by itself on the first start and stands out in Tor's log (`Forum online at: http://….onion`). With `docker compose up --build` (without `-d`) it shows right in the terminal. The key stays in the `tor-data` volume, so the address is the same on later starts.

That is it: the forum comes with a **General** section and with the admin set in `SUPERUSER`/`SUPERPASS`, created on the first start. If that account already exists, it stays as it is (`.env` does not change its password).

Without `SUPERUSER`, create the admin by hand: `sudo docker compose exec forum /forum -make-admin YOUR_NAME` (shows a random password once; if the account already exists, it only promotes it to admin).

**Pick an admin name that says nothing about you.** Anybody can open `/u/NAME` and see that the account is an admin. To change it later, rename the account first and then put the new name in `SUPERUSER` in `.env`, or the next start creates the old one again:

```sh
sudo docker compose exec forum /forum -rename OLD NEW
```

Through the **admin** link at the top of the page you can:
- create, edit and delete sections, and choose each one's category and moderators;
- see the users and ban or unban them, generate a new password (for someone who forgot theirs) or delete the account with all its posts;
- in each thread, delete posts or the whole thread (with confirmation), lock or pin the thread and ban the author.

The **moderators** of a section can do the same inside it, except ban. Reports show up under the **reports** link at the top, for them and for the admins.

Left out on purpose: image uploads (metadata identifies people), "who is online" (exposes when people use the site) and private messages (whoever runs the server could read them). For the same reason, be aware that anyone with access to the database can see who voted for what in polls.

The daily timer makes a backup and rebuilds the images; on Mondays from scratch, to get the security fixes of the Alpine and Tor packages. It does **not** bring new code or new base images: the Dockerfiles pin the bases by digest, so `--pull` changes nothing. All of that arrives only when you apply a tested update (see [Applying on the server](#applying-on-the-server)).

### Protecting the admin account

Whoever finds out the admin's password controls the forum. Use a long random one, kept in a password manager, and turn on **two-step login** under *My account → Two-step login*: logging in then asks for a code from an app too. The app keeps the forum's title and the account's name next to the key.

- The codes depend on the server's clock: keep it synchronized (`timedatectl` must show `System clock synchronized: yes`).
- The key of the codes is readable in the database, so also in its backups: keep the ones off the server encrypted.
- A version of the forum from before two-step login ignores it. After going back to one, the password alone logs in.
- If you lose the app: `sudo docker compose exec forum /forum -totp-off NAME`.

It does not stop somebody with many Tor circuits from using up the account's password tries, which delays your own login. If that happens:

- stay logged in: a session lasts 30 days, and the limit only applies to logging in;
- on the server, `sudo docker compose restart forum` clears the limits, which are kept in memory;
- as a last resort, `sudo docker compose exec forum /forum -make-admin NEW_NAME` creates another admin, whose name nobody knows yet.

## Automatic updates (CI)

The code lives in a **public GitHub repository**, and GitHub Actions tests and updates everything by itself. You step in only when a test fails. Whatever passes the tests is merged into the `dev` branch; once a month all of `dev` is tested again and goes to `main`, with a release listing what changed. The server never talks to GitHub on its own: applying an update to it is still done by hand.

```
Dependabot (weekdays, 05:00 UTC; versions 7+ days old) → PR into dev → full tests
   ├─ passed → automatic merge into dev (any kind: Go, Docker, actions, pip, major)
   └─ failed → tries once more the next day; if it fails again, the PR stays open for you

every day, 07:17 UTC → full tests on dev (new CVEs, new Alpine packages)
   └─ failed → issue "Tests on the dev branch failed" (closes by itself when they pass again)

once a month, along with the daily test → PR dev → main
   ├─ passed → main moves to the tested commit + tag and release (YYYY.MM.DD.N)
   └─ failed → the PR stays open; when dev passes again, it goes in by itself

security alert → PR straight into main (GitHub's rule) → passed → merged at once
change in main → tests → main is brought into dev (on a conflict, it opens a PR for you)
```

The monthly update comes out on the first day of the month on which `dev` has something new. To bring it forward, open a `dev → main` PR yourself: it goes in when the tests on `dev` pass (*Actions → dev-flow → Run workflow* runs them right away). **An open `dev → main` PR is always merged by the automation when the tests pass.**

Full tests, the same on every PR, on `dev` and on `main` (`.github/workflows/tests.yml`), in parallel:

- `check`: `scripts/check.sh` (external URLs, files forbidden in git, `shellcheck`, `gofmt`, `go vet`, `go test -race`, `golangci-lint` with `gosec`; the pre-commit hook runs the same script);
- `audit`: `govulncheck` (known vulnerabilities that the code actually calls) and the CI's own configuration: schemas and `zizmor` (actions without a pinned SHA, script injection, excessive permissions);
- `gitleaks`: secrets in the new commits of each PR and push; in the whole history in the daily test of `dev`;
- `stack`: `scripts/stack-test.sh`, which builds both images from scratch, starts the stack, checks that `forum` and `tor` become healthy, does what a visitor does (sign-up, thread, reply), tests backup + restore (the encrypted one too), checking that the account, the posts and the address came back, and runs the server's `deploy/update.sh`;
- `trivy (forum)` / `trivy (tor)`: fixable HIGH/CRITICAL vulnerabilities in the images that `stack` built (nothing goes to a registry).

Besides these, GitHub's CodeQL analyzes the Go code and the workflows; its alerts show up in the *Security* tab and do not hold merges.

The CI's Go and `golangci-lint` versions come from `Dockerfile` and `ci/tools/Dockerfile`, so Dependabot updates both. The Alpine packages, Tor included, have no pinned version: they come with each build from scratch.

### Ready-made images

After the tests pass on `main`, `publish.yml` sends to GitHub's registry (`ghcr.io`) exactly the images that were tested, without rebuilding. Every Tuesday it tests and publishes again, to bring new Alpine and Tor packages. Each publication has the `latest` tag and a fixed one, `YYYY.MM.DD.N`, where `N` is 1, 2, 3... following the day's publications (in UTC). Releases use the same format with a count of their own, so the same number may not be the same commit: each image's commit is in the summary of the `publish` run.

### Security of the automation

- **A 7-day wait** before accepting a new version, time in which most malicious versions are discovered. Exceptions: security fixes and images whose publication date the registry does not give.
- **The tests only read.** They run third-party code with a token that cannot write and without secrets. What writes is `dev-flow.yml`, which always runs `main`'s copy, never a PR's, and does not execute the tested code.
- **A key for this repository only.** The automation's pushes use a *deploy key* with write access, kept in the `automation` environment, which only jobs on `main` can read. `GITHUB_TOKEN` will not do: it cannot change workflows, and what it pushes does not trigger tests. To replace the key: `ci/setup-github.sh --rotate-key`.
- **PRs from strangers** only run workflows after your click, and are never merged by the automation.
- **The limit of all this:** tests do not prove that a dependency is honest. Before applying on the server, the month's release is worth reading.

### GitHub setup (once)

With `gh` logged in as the repository's owner, and once these workflows are on `main`:

```sh
ci/setup-github.sh
```

The script applies everything and can run again without breaking anything: merge commits only, a read-only token for the workflows (allowed to open PRs), approval for outside PRs, Dependabot, *secret scanning* with push protection, CodeQL, private vulnerability reporting, protection of `main` and `dev` against deletion and force pushes, and the automation's key. The `dev` branch is created by itself.

Do not turn on *Require a pull request* or *Require status checks* on `main` and `dev` without adding *Deploy keys* to the bypass list: the automation would be stuck.

### Applying on the server

When a release comes out (or a security merge into `main`):

```sh
cd /opt/dwforum && sudo git pull && sudo deploy/update.sh
```

With the ready-made images (`FORUM_USE_IMAGES=true` in `.env`), instead:

```sh
cd /opt/dwforum && sudo deploy/update.sh pull
```

In this mode the daily timer only makes the backup, so the Alpine and Tor fixes also arrive only when you run this command: run it at least once a month. If the server has only `docker-compose.yml`, use `sudo docker compose pull && sudo docker compose up -d --wait`. To go back to an earlier version, put `FORUM_TAG=<tag>` in `.env` and repeat.

`update.sh` makes the backup, rebuilds (or downloads) the images with the new versions and only succeeds when the new containers become healthy and Tor is reachable on the network. If the build fails, the old forum stays up. If the new containers do not become healthy, the command fails. To go back to the previous version: `sudo git checkout <previous tag> && sudo deploy/update.sh`; later, to follow `main` again, use `sudo git checkout main`.

The server never talks to GitHub on its own: regular access would leave the server's IP in GitHub's records, tied to this repository. The manual `git pull` or `update.sh pull` is the only connection, only when you decide, and it should go [through Tor](#first-downloads-through-tor).

**A server installed before the repository was public (once).** The server's *deploy key* is no longer needed, and without it the access no longer identifies your account:

```sh
cd /opt/dwforum
sudo git remote set-url origin https://github.com/ArcoverdePedro/dwforum.git
sudo git config --unset core.sshCommand
sudo git pull
```

If the server had a deploy key, delete it in *Settings → Deploy keys* (not `dwforum-automation`, which belongs to the automation).

## Backups: the only thing you need to keep

| Volume | Contents | If you lose it |
|---|---|---|
| `dwforum_tor-data` | **private key of the .onion** | the forum's address changes forever |
| `dwforum_forum-data` | database (`forum.db`) and `backup-1.db` … `backup-7.db` (one copy per weekday, made by the timer) | you lose users and posts |

Copy both off the server now and then. The daily copies cover the last 7 days: they protect against database corruption and against a moderation mistake noticed late, but not against losing the disk ([a copy off the server](#a-copy-off-the-server-every-day) does). They also keep deleted posts for up to 7 days.

Whoever gets the key can put up a copy of the forum at the same address, so the file is encrypted before it touches the disk (`gpg` asks for a passphrase; keep it somewhere else):

```sh
sudo docker run --rm --network none -v dwforum_tor-data:/t:ro -v dwforum_forum-data:/f:ro alpine \
  sh -c 'tar cz /t /f/backup-*.db' | gpg --symmetric --cipher-algo AES256 -o dwforum-backup.tgz.gpg
```

To restore, on a server with the forum installed (this replaces its key and its database):

```sh
cd /opt/dwforum && sudo docker compose stop
gpg -d dwforum-backup.tgz.gpg | sudo docker run --rm -i --network none -v dwforum_tor-data:/t -v dwforum_forum-data:/f alpine \
  sh -c 'tar xz -C / && cp -p "$(ls -t /f/backup-*.db | head -n 1)" /f/forum.db && rm -f /f/forum.db-wal /f/forum.db-shm'
sudo docker compose up -d
```

### A copy off the server, every day

The server encrypts each day's copy to a **public** key and another machine of yours fetches it through Tor. The private key never touches the server, and the server has no password or access to that machine: whoever breaks into it cannot read the copies already made, nor delete the ones already fetched.

On the other machine, make the key pair (it asks for a passphrase) and keep **two copies** of the private one, in different places. Without it, the backups are useless:

```sh
gpg --quick-gen-key dwforum-backup default default never
gpg --armor --export dwforum-backup > dwforum-backup.asc                   # public: goes to the server
gpg --armor --export-secret-keys dwforum-backup > dwforum-backup-PRIVATE.asc   # never on the server
```

Copy `dwforum-backup.asc` to `/etc/dwforum-backup.asc` on the server. There, with the forum running (`YOUR_LOGIN` is the one you use for SSH; `gpg` comes from `sudo apt install gnupg`):

```sh
sudo install -d -g YOUR_LOGIN -m 2750 /var/backups/dwforum     # you may read it, only root writes
sudo /opt/dwforum/deploy/backup-offsite.sh /etc/dwforum-backup.asc /var/backups/dwforum

# From then on, every day after the timer's update:
sudo mkdir -p /etc/systemd/system/forum-update.service.d
printf '[Service]\nExecStartPost=/opt/dwforum/deploy/backup-offsite.sh /etc/dwforum-backup.asc /var/backups/dwforum\n' |
  sudo tee /etc/systemd/system/forum-update.service.d/offsite.conf
sudo systemctl daemon-reload
```

The other machine fetches the files, **always through Tor**, or the server records its address (with `tor` and `torsocks` installed; put it in that machine's `cron`):

```sh
torsocks scp -p 'YOUR_LOGIN@SERVER:/var/backups/dwforum/*.gpg' ~/dwforum-backups/
```

There is one file per weekday, so a new one replaces last week's. They hold the `.onion` key and the newest daily copy of the database, deleted posts included: decide how long you keep older ones, and delete them after that. If a day fails, `systemctl --failed` on the server shows it; check now and then that new files arrive.

To restore one, turn it on your machine into a file with a passphrase, copy that to the server and follow the restore above. The private key stays where it is:

```sh
gpg -d dwforum-N.tgz.gpg | gpg --symmetric --cipher-algo AES256 -o dwforum-backup.tgz.gpg
```

Try the restore once, on another machine: a backup never restored is only a hope. Do not leave both running, or they compete for the address.

## Configuration (`.env`)

| Variable | Default | |
|---|---|---|
| `FORUM_TITLE` | `Forum` | name shown |
| `FORUM_REGISTRATION_OPEN` | `true` | `false` closes new sign-ups |
| `FORUM_REGISTRATION_CODE` | (none) | invitation code asked for at sign-up, 10 characters or more; recommended, since without one anybody can create accounts in bulk |
| `FORUM_MAX_DB_MB` | `2048` | past this size of the database only admins can post, and sign-ups stop (`0`: no limit); each of the 7 daily backups may take as much |
| `FORUM_POST_BURST` | `5` | posts in a row allowed per user before the limit (admins have no limit) |
| `FORUM_POST_COOLDOWN` | `15` | after the burst, seconds until each new post is allowed |

## Development

With Go installed (the version in `go.mod`; with `GOTOOLCHAIN=auto`, the default, `go` downloads the right version by itself):

```sh
go test ./...
FORUM_DB=./dev.db FORUM_ADDR=:8080 go run .      # http://localhost:8080
FORUM_DB=./dev.db go run . -make-admin boss     # local admin
git config core.hooksPath .githooks             # pre-commit: scripts/check.sh + gitleaks
scripts/check.sh                                # the same as the CI job `check`
scripts/stack-test.sh                           # starts the whole stack as a separate project and tests it (Docker)
```

`scripts/check.sh` does the quick checks: external URLs, files forbidden in git (`.env`, `*.db`, Tor keys, backups), `shellcheck`, `gofmt`, `go vet`, `go test -race` and, if installed, `golangci-lint`. `scripts/stack-test.sh` builds both images from scratch, starts the stack with volumes of its own (it does not touch a forum that is running) and checks that the containers become healthy, that the page opens through the socket, that one can sign up and post, that a restored backup goes back to the right state and that `deploy/update.sh` works.

Without Go installed:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.27.5-alpine go test ./...
```

A `forum.db` from any earlier version is updated by itself on the first start, without losing anything: accounts, passwords, posts and sessions stay valid. The update removes nothing from the database, so the earlier version can open it too, if you need to go back. A first section still at its old address, from before the forum was in English, moves to `/b/general`; links to the old address stop working.

## Operational care

- The forum can be recognized as dwforum: its pages and their headers are the same as this public repository's. Whoever runs it should not be known for doing so.
- Do not run other public services (a regular website, SSH with an identifiable banner, etc.) on the same server without thinking about correlation.
- The forum shows times in UTC (without saying so on the pages) and does not log IPs or user agents. Docker's logs keep only app errors and Tor's messages (rotated, 10 MB at most).
- If an update leaves the forum down, the timer fails: check with `systemctl --failed` and `journalctl -u forum-update`.
- Each account can write 2 MB of text a day (admins have no limit).
- If spam shows up, set an invitation code (`FORUM_REGISTRATION_CODE`), close sign-ups (`FORUM_REGISTRATION_OPEN=false`) or raise `FORUM_POST_COOLDOWN` / lower `FORUM_POST_BURST`, and use "ban" with "delete posts" ticked.
