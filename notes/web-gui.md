# Web GUI with sign-in

Part of the Tramline engineering notes, see the [index](README.md). Other sections are named in the text, as in "see Web page": the index says which file each is in.

## Web GUI, served by the Pi

**Built 2026-11-29, `go test`, headless Chrome and curl on the simulator only, not installed.** The user asked for a second way to reach the full GUI: served by the server itself and signed in with OpenID Connect through their Pocket ID, instead of a client certificate, published as `https://print.devops.lan` by nginx in a Docker container on the Pi, which terminates TLS. `tramline gui` on a computer is unchanged and needs no OIDC. The Pi side, nginx and Pocket ID's client, is the user's, in system-config.

**Shape:** an opt-in `web_gui` section in `/etc/tramline/config.json`, absent meaning off. With it the server opens a second listener, plain HTTP, on the interfaces it names, `docker0` on port 8727 by default, which nginx reaches as `host.docker.internal`. It serves the GUI's page and routes behind a sign-in. The API's port, 8726, is untouched: mutual TLS with an allowed certificate for the API, and the read-only page over plain HTTP, with no GUI and no sign-in there, which a test checks.

### Config

```json
"web_gui": {
  "listen_interfaces": ["docker0"],
  "port": 8727,
  "public_url": "https://print.devops.lan",
  "oidc": {
    "issuer": "https://auth.devops.lan",
    "client_id": "<Pocket ID's client ID>",
    "client_secret_file": "/etc/tramline/oidc-client-secret",
    "allowed_groups": []
  }
}
```

| Field | Default | What it is |
|---|---|---|
| `listen_interfaces` | required, or `listen` | Interfaces to listen on, as the top-level one, through the same `InterfaceListener` |
| `port` | `8727` | Must differ from the API's `port` |
| `listen` | none | One fixed `address:port` instead of the two above, as the simulator uses |
| `public_url` | required | The proxy's address, `https://`, or `http://` on a loopback address only. No path, query or user. The redirect address and the origin requests must come from are made from this alone, never from `Host` or `X-Forwarded-*` |
| `oidc.issuer` | required | Exactly as the ID tokens' `iss` gives it, `https://` |
| `oidc.client_id` | required | |
| `oidc.client_secret_file` | required | Absolute path of a file holding only the secret, surrounding space ignored, at most 4 KB. Read again for each sign-in, so a new secret needs no restart. The server logs if it can't read it, or if anyone may read it, and never logs or shows the secret itself |
| `oidc.allowed_groups` | `[]` | If any, a user must be in one, by the ID token's `groups` claim, and the `groups` scope is asked for. Empty lets in anyone Pocket ID signs in for this client, so Pocket ID's own access settings for the client are the gate, as on the user's other sites |

Unknown fields are refused, as everywhere in the config, so a `client_secret` field can't be put there by mistake.

### Pocket ID's client

- **Callback URL:** `https://print.devops.lan/auth/callback`, `public_url` followed by `/auth/callback`.
- **Confidential client** (not public), with **PKCE on**: Tramline always sends an S256 challenge, and with PKCE on Pocket ID also insists on it.
- **Scopes asked for:** `openid profile`, and `groups` only when `allowed_groups` isn't empty.
- **The secret goes to the token endpoint** by `client_secret_basic`, or `client_secret_post` if discovery offers only that.
- **Logout URL:** none. Signing out ends Tramline's session only, not the Pocket ID one, so it doesn't sign the user out of their other sites.

### Code, and why it's built this way

- **The same front end, not a fork.** `internal/gui` was split: `App` is the page and its routes, `/v1/...` from `APIRoutes`, `/pi/...`, `/gui/info` and `/gui/upload`, with no sign-in of its own. It reaches the server through a `Pi`: an `http.Handler` for the API, one for the read-only page's `/api/...`, and `Files` for uploads.
  - `tramline gui` is `Server`: `App` behind the one-time link, the cookie, the `Host` and `Origin` checks, as before. Its `Pi` is the reverse proxy over mutual TLS and the page over plain HTTP, the same code as before.
  - The web GUI is `App` behind `internal/webgui`. Its `Pi` is `Server.InProcessAPI()`, the API's own routes without the certificate check, `Server.WebHandler()`, and `gui.HandlerFiles`, which calls the API's `GET` and `PUT /v1/files/{name}` in the process. So every rule the API has applies as it does to the CLI, an upload passes the same checks, nothing goes over the network, and only the routes in `APIRoutes` can be reached, whoever is signed in.
  - **Why in-process handlers, not a loopback mTLS client:** the server would need a client key of its own, allowed in its own list, and a connection to itself. A handler is simpler and can't be pointed anywhere else. `InProcessAPI` isn't served on any listener, which a test checks.
- **The page knows which it is from `/gui/info`:** only the web GUI adds `mode: "web"`, the user, the CSRF token and the sign-in paths, through `AppOptions.Info`. With them, the page shows "Signed in as …" and Sign out under its title, sends the token, and on a 401 offers "Sign in again". Without them it's `tramline gui`'s page as before, which headless Chrome confirmed. Nothing of the local sign-in, the link or its token, is in `App`.
- `internal/oidc`: discovery, the authorization address, the code exchange and ID token checks, standard library only. `internal/oidc/oidcfake`: a provider for tests and the simulator.
- `webgui_cmd.go` puts it together in `tramline serve`, and `server.Serve` runs the listener with no read or write time limit, as streams and uploads outlast any.

### Sign-in

- **Authorization code flow with PKCE S256, `state` and `nonce`,** each 32 random bytes. `GET /auth/login` keeps them in memory under a random ID in a `__Host-tramline-login` cookie, 10 minutes, and sends the browser to Pocket ID. The callback must bring that cookie and the same `state`, compared in constant time, and the sign-in is forgotten whatever happens, so a callback works once, in the browser that started it.
- **Discovery** is fetched when first needed, and kept for a day. If Pocket ID is down, the sign-in page says to try again in a moment and the next sign-in fetches it again, so it never stops the server starting. The server also tries once at startup, to log a problem early, such as the LAN CA not being trusted. Its `issuer` must be the configured one, its endpoints `https`, and it must offer S256 and the code flow, when it lists them. Redirects aren't followed, so nothing sent to Pocket ID can be sent on elsewhere.
- **The ID token is checked** even though it comes straight from the token endpoint over TLS: the signature against Pocket ID's JWKS, RS256, RS384, RS512, PS256 to PS512, ES256, ES384, ES512 or EdDSA, with `none` and the HMAC algorithms refused, RSA keys of at least 2048 bits, EC points checked to be on their curve. An unknown `kid` fetches the keys again, at most every 30 seconds. Then `iss`, `aud` with `azp` when there are several audiences, `exp`, `iat` and `nbf` with a minute's skew, a subject, and the `nonce`. Critical header fields are refused.
- **Who's shown and logged:** `preferred_username`, else `name`, `email` or the subject.
- **The log says** `web gui: signed in "alex" (subject "…")`, `signed out`, each command, as `web gui: "alex": POST /v1/print`, and why a sign-in failed, such as `the state doesn't match`, `ID token: it has expired` or `isn't in any of the allowed groups`. Never a token, a code or the secret. What the browser is shown is fixed text, with nothing from the request.

### Sessions

- **Random 32-byte IDs, kept server-side** in memory, by their SHA-256, in a `__Host-tramline-session` cookie: `Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/`, no domain. Lax, not Strict, as the redirect back from Pocket ID wouldn't carry a Strict cookie. With an `http://127.0.0.1` public URL, the simulator's, the names have no `__Host-` and the cookies aren't `Secure`, as a browser won't keep those from plain http.
- **12 hours at most,** and 1 hour unused. The page asks for the status every 5 seconds while it's showing, so a tab left open in view stays signed in until the 12 hours.
- **Sign out** is a POST with the CSRF token, which ends the session and any status stream it has open, and shows a "Signed out" page with "Sign in again". A session running out ends its streams the same way, checked every minute.
- **Not kept over a restart:** after one, the page offers "Sign in again", which is usually one click, as Pocket ID remembers the user. At most 64 sessions and 64 sign-ins in progress, the oldest dropped first.
- **Signed-out requests:** the page itself goes to `/auth/login`, anything else gets a 401 with `{"sign_in": "/auth/login"}`.

### CSRF and other sites

- **Anything but GET and HEAD** needs `Origin` to be exactly `public_url` and the session's own CSRF token in `X-Tramline-CSRF`, compared in constant time. The token only comes from `/gui/info`, which another site can't read. The `Origin` check is what `tramline gui` does too.
- **`Sec-Fetch-Site` other than `same-origin` or `none` is refused,** apart from a browser going to the page itself, `GET /` with `Sec-Fetch-Mode: navigate`, so a link from a dashboard works, though nothing else can be read or sent from another site.
- **Only `/auth/login`, `/auth/callback`, `/auth/signed-out`, `POST /auth/logout`** (which checks `Origin` and the token) and the sign-in pages' style and icon need no session. The page, its scripts, the 3D view's files and models, the API, both status streams and uploads all need one, which a test checks route by route.
- The same content security policy as `tramline gui`, and `X-Frame-Options: DENY`.

### The reverse proxy

- **Plain HTTP to `host.docker.internal:8727`,** no WebSocket. Nothing needs a header from nginx: `Host` and `X-Forwarded-*` are ignored, and `Origin` comes from the browser.
- **Status streams:** `GET /v1/events` and `GET /pi/events` are server-sent events. Both answer `X-Accel-Buffering: no`, which nginx honours, so they aren't buffered without any setting, though `proxy_buffering off` for them does no harm. An event comes at least once a second, so nginx's default 60-second `proxy_read_timeout` is fine.
- **Uploads:** `POST /gui/upload?name=…` with the file as the body, up to `MaxUpload`, 256 MB, so `client_max_body_size 256m`. `proxy_request_buffering off` lets the page's progress follow the upload to the Pi rather than to nginx.
- **`docker0` with no container on it** is link-down but keeps its address, and `InterfaceListener` doesn't look at whether an interface is up, so it listens all the same, and the host and containers on other bridges can reach it. If Docker starts after Tramline, the address is picked up within 30 seconds.

### Trying it on the simulator

```sh
./sim-gui.sh --web [--minutes <n>] [--fail-tram] [--no-open] [--port <n>] [file.gcode ...]
```

As `sim-gui.sh`, but the simulated server serves the web GUI on the next port up, 18727, from `http://127.0.0.1:18727`, with `serve --sim --sim-oidc`, which runs `oidcfake` on 18728 at the config's `issuer`. It signs anyone in as `sim` without asking, so it's refused without `--sim`, and the secret is a random one in the temporary folder. The address it shows carries nothing secret.

### Tested

- `go test`: in `internal/oidc`, a sign-in with RS256 and ES256, the address's PKCE, state and nonce, RFC 7636's example challenge, a wrong verifier, `client_secret_post` when it's the only one offered, a changed claim, another key's signature, no signature, `alg: none`, HS256 made with the client secret, the wrong issuer, audience or `azp`, expired, no expiry, issued in the future, not yet valid, the wrong or no nonce, an unknown `kid` refetching once the keys rotate, discovery naming another issuer, discovery retried after Pocket ID was down, and the secret file. In `internal/webgui`, the whole flow, each route needing a session, a wrong `state`, another browser's callback, a callback used twice or after 10 minutes, Pocket ID's refusal with markup in it, a wrong nonce and `alg: none` from the provider, allowed groups both ways, idle and absolute expiry, each CSRF case, sign-out ending a stream and refusing a forged sign-out, the cookies' attributes, and the redirect address with a forged `Host` and `X-Forwarded-Host`. Then a real `server.Server` with the web GUI: status, the page's status, an upload kept and then skipped, a bad name, unlisted routes refused, and the API's port unchanged. `internal/config`: the section and its refusals.
- **Simulator, 2026-11-29:** curl through the sign-in, a command refused without the token and done with it, an upload, both streams with `X-Accel-Buffering: no`, sign-out, and the log. Headless Chrome: signed in, "Signed in as sim · Sign out", power on from the page, Sign out to the "Signed out" page, no script errors, and `tramline gui` with nothing of this showing.

### Not proven

- Pocket ID itself: its discovery, its keys' algorithm, how it sends `groups`, and whether it minds PKCE with the client's PKCE setting off. The fake follows the standard and Pocket ID's endpoint names.
- nginx in front, on the Pi, and a real `docker0` that's link-down. The listener's code doesn't look at link state, but that hasn't been run there.
- A phone signing in, and the GUI's layout there, which is the desktop GUI's.
- A large upload through nginx.
