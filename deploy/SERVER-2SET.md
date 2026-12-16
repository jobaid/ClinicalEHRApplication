# Production: my.2set.com

| | |
|---|---|
| App URL | **https://my.2set.com** |
| Server | `85.208.157.177` (Ubuntu, plain nginx, no control panel, shared with other sites) |
| Folder | `/opt/billing` |
| Web (frontend + `/api`) | `127.0.0.1:8040`, the port nginx proxies to |
| API (direct, health checks only) | `127.0.0.1:8041` |
| DNS | Cloudflare |

Both ports are bound to loopback. The internet reaches the app only through nginx on 443. Do not
open 8040 or 8041 in any firewall.

---

## 0. Cloudflare (do this first)

1. **DNS → Records:** `A  my  85.208.157.177`.
2. While the certificate is issued (step 4), set that record to **DNS only** (grey cloud), *or*
   make sure **SSL/TLS → Edge Certificates → Always Use HTTPS** is off. Otherwise Let's Encrypt's
   HTTP check is redirected to HTTPS and lands on the server's existing HTTPS site, which today
   redirects `my.2set.com` to `www.nurfl.com`, and the challenge fails.
3. After step 4 succeeds, turn the proxy back on (orange cloud) and set **SSL/TLS → Overview →
   Full (strict)**. "Flexible" causes an endless redirect loop with this setup.

## 1. Get the code

```bash
ssh root@85.208.157.177
git clone https://github.com/jobaid/ClinicalEHRApplication.git /opt/billing
cd /opt/billing
```

If the repository is private, Git asks for a username and a GitHub **personal access token**
(not your password), or add a deploy key to the repo first.

## 2. Configure `.env.docker`

```bash
cd /opt/billing
cat > .env.docker <<EOF
POSTGRES_DB=medbill
POSTGRES_USER=medbill
POSTGRES_PASSWORD=$(openssl rand -hex 32)
JWT_SECRET=$(openssl rand -base64 48 | tr -d '\n')
CORS_ORIGINS=https://my.2set.com
WEB_PORT=127.0.0.1:8040
API_PORT=127.0.0.1:8041
MFA_ENFORCEMENT=all
BOOTSTRAP_ADMIN_EMAIL=admin@2set.com
BOOTSTRAP_ADMIN_PASSWORD=$(openssl rand -base64 18)
EOF
chmod 600 .env.docker
grep BOOTSTRAP_ADMIN .env.docker      # note the admin password - it is your first sign-in
```

Skip the two `BOOTSTRAP_ADMIN_*` lines if you are restoring an existing database dump in step 3:
the dump already contains your accounts.

The password uses hex because it is placed inside a `postgres://` URL, where `/`, `+` and `=` from
base64 would break the connection string.

## 3. Start the stack

```bash
sudo bash /opt/billing/deploy/setup-server.sh
```

It installs Docker if missing, refuses to start if 8040/8041 are already taken by something else,
builds and starts the three containers, and checks the schema.

To bring your existing data across, copy the dump up from your PC first, then pass it:

```bash
# on your PC
scp medbill.dump root@85.208.157.177:/opt/billing/
# on the server
sudo DUMP=/opt/billing/medbill.dump bash /opt/billing/deploy/setup-server.sh
```

## 4. HTTPS on my.2set.com

```bash
sudo DOMAIN=my.2set.com UPSTREAM=127.0.0.1:8040 CLOUDFLARE=1 EMAIL=you@example.com \
     bash /opt/billing/deploy/setup-nginx.sh
```

This adds its own site file (`/etc/nginx/sites-available/billing-my.2set.com`), gets a Let's
Encrypt certificate, and turns on HTTP → HTTPS redirect. It does not change the server's other
sites or the default site. `CLOUDFLARE=1` makes logs and sign-in records show the visitor's real IP
instead of Cloudflare's.

Then go back to step 0.3 and turn the Cloudflare proxy back on.

## 5. Check it

```bash
curl -s http://127.0.0.1:8041/api/health        # API directly
curl -s http://127.0.0.1:8040/api/health        # through the web container
curl -sI https://my.2set.com | head -3          # public, expect 200
```

Open https://my.2set.com, sign in with the bootstrap admin, enrol an authenticator, change the
password, then delete the `BOOTSTRAP_ADMIN_*` lines from `.env.docker` and run
`docker compose --env-file .env.docker up -d`.

## 6. Outgoing email

"Forgot password?" and emailed patient records need a mail account. Sign in as a Super Admin, open
**Settings → Email**, fill in **Practice email account**, save, and send a test message. Gmail and
Yahoo need an *app password*, not the normal one. Nothing has to be changed on the server.

- Reset links go to the admin. A Super Admin's own link goes to the address they sign in with, and
  links for all other users go to every active Super Admin. That address has to be a real mailbox;
  change it under **Settings → Email → Admin email**.
- Links use `APP_URL` from `.env.docker`, or the first entry of `CORS_ORIGINS` when it is blank.
- The saved mail password is encrypted with a key derived from `JWT_SECRET`. If that value ever
  changes, enter the mail passwords again.
- Some hosting companies block outgoing mail ports. If the test message times out, ask the host to
  open 587.

Sessions end after `SESSION_IDLE_MINUTES` (30) without activity.

## Updating later

See [DEPLOYMENT.md](../DEPLOYMENT.md). In short, from `/opt/billing`: back up, `git pull`,
`docker compose --env-file .env.docker up -d --build`. Never `down -v`.
