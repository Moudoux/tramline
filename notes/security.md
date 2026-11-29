# Security

Part of the Tramline engineering notes, see the [index](README.md). Other sections are named in the text, as in "see Web page": the index says which file each is in.

With SSH gone, Tramline must provide its own access control and encryption. Anyone who can send commands can heat the printer or start it moving, and the Pi's firewall is off (`ufw` inactive).

**Mutual TLS, chosen by the user over a shared token.** Each side has its own key pair and self-signed certificate, and trusts the other by SHA-256 fingerprint. There's no certificate authority.

- **Server identity:** `tramline init` creates the server's key. The client gets its fingerprint at login, not from the first connection, and refuses any other server.
- **Client identity:** `tramline keygen` creates the key on the client, so a private key never has to move between machines. TLS proves the client holds it, and it's never sent.
- **Allow list:** `tramline allow <fingerprint>` adds a client to `/var/lib/tramline/clients.allow`, which holds only public fingerprints. It's read for every connection and request, so allowing or revoking needs no restart, and revoking also cuts off open connections. A missing or corrupted list denies everyone.
- **TLS 1.3 only.** Every API endpoint needs an allowed certificate. Plain HTTP on the same port reaches only the read-only web page, which the user asked for on 2026-11-04, see Web page.
- **Listening addresses:** the LAN and Tailscale, decided by the user on 2026-11-04, which replaces LAN only. The server listens on the addresses of each interface in `listen_interfaces`, which are `eth0` and `tailscale0`. The API doesn't listen on `eth0.2` or the Docker bridges, and "all interfaces" stays refused. The web GUI, if configured, has its own listener on `docker0` for nginx, see The web GUI's sign-in below. Containers could still route to it, which is why client certificates are required. See Listening by interface.
- **Limits enforced by the server,** not the client: see Safety rules.
- **Files:** uploaded names are restricted to a safe character set and length, with a maximum upload size.
- **The web GUI, opt-in, since 2026-11-29:** the full GUI served by the server behind an OpenID Connect sign-in, for nginx at `https://print.devops.lan`, see Web GUI, served by the Pi. It's the one way besides a client certificate to control the printer, so it's built as the primary interface's security.

**What this doesn't solve:** `client.key` is a plain file with owner-only permissions. Claude Code's global settings deny its file tools access, but shell commands aren't fully covered, so anything running as the user could still read it. Whoever copies it can control Tramline until it's revoked. A key store that needs unlocking would stop Claude running commands unattended.

### The web GUI's sign-in

**What it adds to the attack surface:** with `web_gui` set, a second listener, plain HTTP on `docker0`'s address, where anyone Pocket ID signs in for Tramline's client, or in `allowed_groups`, can do everything the client's commands do, through nginx. Anything that can reach that address, the Pi itself, its containers, and a LAN machine that routes `172.17.0.0/16` through the Pi, can talk to it without nginx, but gains nothing by it: every route but the sign-in needs a session, the redirect goes to `public_url` whatever the request says, and commands need the public origin and the session's token.

**Why that's acceptable:**

- **Pocket ID is the gate,** with its passkeys, as for the user's other sites, and Tramline checks what it gets: the code flow with PKCE, `state` tied to the browser by a cookie, `nonce`, and the ID token's signature, issuer, audience and times, with `none` and HMAC refused. Only the token endpoint's answer is used, never a token from the browser.
- **Sessions are server-side,** random, 12 hours at most and 1 hour unused, ended by signing out or a restart, in `__Host-` cookies that are `Secure`, `HttpOnly` and `SameSite=Lax`.
- **CSRF:** every command needs the public origin and a per-session token in a header, and requests from other sites are refused, apart from following a link to the page.
- **The Pi's rules still decide,** as the web GUI calls the API's own handlers in the process: the bed-clear confirmation, power off refused while hot, the routes `tramline gui` may use and no others, and the upload limits.
- **The API keeps needing a client certificate:** the web GUI isn't on port 8726, and the API's handlers without the check are only called in the process, never served. Tests check both.
- **Secrets:** the client secret is in its own file, root:tramline 640, never in the config, never logged or shown, and read only at startup, to check it can be, and for each token request. Tramline logs sign-ins, sign-outs, failures and each command by user, never a token or code.

**What it doesn't solve:**

- Between nginx and Tramline the session cookie travels as plain HTTP, over the Pi's own Docker bridge. Something on the Pi that could watch that could take a session, but it could already read the client secret or the API's keys.
- A session isn't ended when a user is disabled in Pocket ID, only when it runs out, by 12 hours at most.
- With `allowed_groups` empty, anyone Pocket ID lets through Tramline's client gets in, so that client's access settings in Pocket ID matter as much as Tramline's.
