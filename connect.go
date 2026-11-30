package main

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/osshield/gopbs/pbs"
)

// conn is an authenticated connection to one server.
type conn struct {
	p      Profile
	auth   pbs.Auth
	crypt  *pbs.CryptConfig
	master *rsa.PrivateKey

	mu      sync.Mutex
	clients map[[2]string]*pbs.Client
}

func (c *conn) cfg(datastore, ns string) pbs.Config {
	return pbs.Config{
		BaseURL:         c.p.URL,
		Auth:            c.auth,
		Fingerprint:     c.p.Fingerprint,
		InsecureSkipAll: c.p.Insecure,
		Datastore:       datastore,
		Namespace:       ns,
		Crypt:           c.crypt,
	}
}

// client returns a cached client per datastore and namespace, so a ticket
// is renewed once per client rather than logged in per request.
// ponytail: each client renews on its own from the login ticket; a session
// older than the ticket lifetime (2h) on a fresh datastore needs a reconnect.
func (c *conn) client(datastore, ns string) (*pbs.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := [2]string{datastore, ns}
	if cl := c.clients[k]; cl != nil {
		return cl, nil
	}
	cl, err := pbs.NewClient(c.cfg(datastore, ns))
	if err != nil {
		return nil, err
	}
	c.clients[k] = cl
	return cl, nil
}

func timeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Minute)
}

// connect runs the connection steps, prompting where needed: certificate
// trust, login, encryption keys, then the datastore list.
func connect(a *app, p Profile) tea.Cmd {
	c := &conn{p: p, clients: map[[2]string]*pbs.Client{}}
	if p.Fingerprint != "" || p.Insecure {
		return loginStep(a, c)
	}
	return a.run("checking certificate", func() (doMsg, error) {
		fp, err := probeTLS(p.URL)
		if err != nil {
			return nil, err
		}
		if fp == "" { // trusted by the system CAs
			return func(a *app) tea.Cmd { return loginStep(a, c) }, nil
		}
		return func(a *app) tea.Cmd {
			return a.push(&confirmScreen{name: "trust certificate", text: fmt.Sprintf(
				"The certificate of %s is not trusted by the system.\n\nSHA-256 fingerprint:\n\n  %s\n\nCompare it with the PBS dashboard (Show Fingerprint).\nTrust it and save it in profile %q?",
				p.URL, fp, p.Name),
				yes: func(a *app) tea.Cmd {
					c.p.Fingerprint = fp
					a.updateProfile(p.Name, func(q *Profile) { q.Fingerprint = fp })
					return loginStep(a, c)
				}})
		}, nil
	})
}

// probeTLS returns "" when the server's certificate chain verifies, and
// its fingerprint otherwise.
func probeTLS(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "8007")
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	if tc, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: u.Hostname()}); err == nil {
		tc.Close()
		return "", nil
	}
	tc, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return "", err
	}
	defer tc.Close()
	sum := sha256.Sum256(tc.ConnectionState().PeerCertificates[0].Raw)
	return strings.ReplaceAll(fmt.Sprintf("% X", sum[:]), " ", ":"), nil
}

// withSecret hands a stored secret to then, or prompts for it (offering to
// store it).
func withSecret(a *app, profile, kind, label string, then func(a *app, secret string) tea.Cmd) tea.Cmd {
	if v, err := secretGet(profile, kind); err == nil {
		return then(a, v)
	}
	where := "keyring"
	if !keyringOK() {
		where = vaultPath
	}
	f := &formScreen{name: strings.ToLower(label), fields: []*field{
		newField(label, "", "", true),
		optionField("Remember in "+where, []string{"no", "yes"}, "no"),
	}}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		v := f.fields[0].input.Value()
		a.popScreen(f)
		next := func(a *app) tea.Cmd { return then(a, v) }
		if f.fields[1].value() == "yes" {
			return storeSecret(a, profile, kind, v, next)
		}
		return next(a)
	}
	return a.push(f)
}

// storeSecret saves a secret, first asking for the file store's password if
// the keyring is unavailable and the store is locked, then continues.
func storeSecret(a *app, profile, kind, value string, then func(a *app) tea.Cmd) tea.Cmd {
	err := secretSet(profile, kind, value)
	if errors.Is(err, errVaultLocked) {
		return vaultForm(a, func(a *app) tea.Cmd {
			a.fail(secretSet(profile, kind, value))
			return then(a)
		})
	}
	if err != nil {
		a.fail(fmt.Errorf("storing secret: %w", err))
	}
	return then(a)
}

// vaultForm unlocks (or creates) the encrypted file store used when the OS
// keyring is unavailable.
func vaultForm(a *app, then func(a *app) tea.Cmd) tea.Cmd {
	creating := !vaultExists()
	f := &formScreen{name: "secret store", fields: []*field{newField("Password", "", "", true)}}
	if creating {
		f.note = "The OS keyring is unavailable. Choose a password to store secrets encrypted in " + vaultPath + "."
		f.fields = append(f.fields, newField("Repeat", "", "", true))
	} else {
		f.note = "The OS keyring is unavailable. Enter the password of " + vaultPath +
			" to use the secrets stored there (esc: skip, secrets are asked on connect)."
	}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		pass := f.fields[0].input.Value()
		if creating && pass != f.fields[1].input.Value() {
			a.fail(errors.New("passwords differ"))
			return nil
		}
		if err := vaultUnlock(pass); err != nil {
			a.fail(err)
			return nil
		}
		a.popScreen(f)
		return then(a)
	}
	return a.push(f)
}

func loginStep(a *app, c *conn) tea.Cmd {
	p := c.p
	switch p.Auth {
	case "token":
		return withSecret(a, p.Name, secretLogin, "Token secret", func(a *app, secret string) tea.Cmd {
			c.auth = pbs.TokenAuth{AuthID: p.User, Secret: secret}
			return keyStep(a, c)
		})
	case "password":
		return withSecret(a, p.Name, secretLogin, "Password", func(a *app, pw string) tea.Cmd {
			return a.run("logging in", func() (doMsg, error) {
				cl, err := pbs.NewClient(c.cfg("", ""))
				if err != nil {
					return nil, err
				}
				ctx, cancel := timeout()
				defer cancel()
				res, err := cl.Login(ctx, p.User, pw)
				if err != nil {
					if errors.Is(err, pbs.ErrAuth) {
						secretDelete(p.Name, secretLogin) // ask again next time
					}
					return nil, err
				}
				if res.TFA != nil {
					return func(a *app) tea.Cmd { return tfaStep(a, c, res.TFA) }, nil
				}
				return func(a *app) tea.Cmd { c.auth = res.Auth; return keyStep(a, c) }, nil
			})
		})
	case "oidc":
		return oidcStep(a, c)
	}
	a.fail(fmt.Errorf("profile %q: unknown auth type %q", p.Name, p.Auth))
	return nil
}

func tfaStep(a *app, c *conn, ch *pbs.TFAChallenge) tea.Cmd {
	var kinds []string
	for _, t := range ch.Types {
		if t == "totp" || t == "recovery" || t == "yubico" {
			kinds = append(kinds, t)
		}
	}
	if len(kinds) == 0 {
		a.fail(fmt.Errorf("second factor %v cannot be used from a terminal; use an API token", ch.Types))
		return nil
	}
	f := &formScreen{name: "second factor", note: "This account requires a second factor.", fields: []*field{
		optionField("Type", kinds, "totp"),
		newField("Code", "", "", false),
	}, focus: 1}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		kind, code := f.fields[0].value(), f.fields[1].value()
		return a.run("verifying", func() (doMsg, error) {
			ctx, cancel := timeout()
			defer cancel()
			auth, err := ch.Respond(ctx, kind, code)
			if err != nil {
				return nil, err
			}
			return func(a *app) tea.Cmd { a.popScreen(f); c.auth = auth; return keyStep(a, c) }, nil
		})
	}
	return a.push(f)
}

// oidcStep logs in through the browser: a listener on the redirect URL
// catches the provider's redirect; pasting the redirected URL works too
// (for a browser on another machine).
func oidcStep(a *app, c *conn) tea.Cmd {
	p := c.p
	redirect := p.redirect()
	ru, err := url.Parse(redirect)
	if err != nil {
		a.fail(fmt.Errorf("redirect URL: %w", err))
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	got := make(chan url.Values, 1)
	deliver := func(q url.Values) {
		select {
		case got <- q:
		default:
		}
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("code") == "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, "pbstui: login received, you can close this tab.")
		deliver(r.URL.Query())
	})}
	note := ""
	if ln, err := net.Listen("tcp", ru.Host); err == nil {
		go srv.Serve(ln)
	} else {
		note = fmt.Sprintf("(cannot listen on %s: %v — paste the redirected URL below)\n", ru.Host, err)
	}
	stop := func() { cancel(); srv.Close() }

	cl, err := pbs.NewClient(c.cfg("", ""))
	if err != nil {
		stop()
		a.fail(err)
		return nil
	}
	return a.run("requesting login URL", func() (doMsg, error) {
		authURL, err := cl.OpenIDAuthURL(ctx, p.Realm, redirect)
		if err != nil {
			stop()
			return nil, err
		}
		openBrowser(authURL)
		return func(a *app) tea.Cmd {
			f := &formScreen{name: "openid login",
				note: note + "Log in with your browser. If it did not open, visit:\n\n" + authURL +
					"\n\nWaiting for the redirect to " + redirect,
				fields:  []*field{newField("Or paste redirected URL", "", "", false)},
				onClose: stop}
			f.submit = func(a *app, f *formScreen) tea.Cmd {
				u, err := url.Parse(f.fields[0].value())
				if err != nil || u.Query().Get("code") == "" {
					a.fail(errors.New("that URL carries no code parameter"))
					return nil
				}
				deliver(u.Query())
				return nil
			}
			wait := a.run("waiting for OpenID login", func() (doMsg, error) {
				var q url.Values
				select {
				case q = <-got:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				auth, err := cl.OpenIDLogin(ctx, q.Get("state"), q.Get("code"), redirect)
				if err != nil {
					return nil, err
				}
				return func(a *app) tea.Cmd { a.popScreen(f); stop(); c.auth = auth; return keyStep(a, c) }, nil
			})
			return tea.Batch(a.push(f), wait)
		}, nil
	})
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

// keyStep loads the encryption key and master key, prompting for
// passphrases, then lists the datastores.
func keyStep(a *app, c *conn) tea.Cmd {
	p := c.p
	if p.KeyFile != "" && c.crypt == nil {
		data, err := os.ReadFile(p.KeyFile)
		if err != nil {
			a.fail(err)
			return nil
		}
		if info, err := pbs.LoadKeyFile(data, nil); err == nil {
			c.crypt = info.CryptConfig(pbs.CryptModeEncrypt)
			return keyStep(a, c)
		}
		return withSecret(a, p.Name, secretKeyPass, "Key file passphrase", func(a *app, pass string) tea.Cmd {
			info, err := pbs.LoadKeyFile(data, []byte(pass))
			if err != nil {
				secretDelete(p.Name, secretKeyPass)
				a.fail(err)
				return nil
			}
			c.crypt = info.CryptConfig(pbs.CryptModeEncrypt)
			return keyStep(a, c)
		})
	}
	if p.MasterKeyFile != "" && c.master == nil {
		data, err := os.ReadFile(p.MasterKeyFile)
		if err != nil {
			a.fail(err)
			return nil
		}
		if k, err := pbs.LoadMasterKey(data, nil); err == nil {
			c.master = k
			return keyStep(a, c)
		}
		return withSecret(a, p.Name, secretMasterKey, "Master key passphrase", func(a *app, pass string) tea.Cmd {
			k, err := pbs.LoadMasterKey(data, []byte(pass))
			if err != nil {
				secretDelete(p.Name, secretMasterKey)
				a.fail(err)
				return nil
			}
			c.master = k
			return keyStep(a, c)
		})
	}
	// With a datastore configured, start there: a token limited to it (or
	// to a namespace in it) may not be allowed to list datastores.
	return a.run("connecting", func() (doMsg, error) {
		cl, err := c.client(p.Datastore, p.Namespace)
		if err != nil {
			return nil, err
		}
		ctx, cancel := timeout()
		defer cancel()
		var stores []pbs.Datastore
		if p.Datastore == "" {
			stores, err = cl.ListDatastores(ctx)
		} else {
			_, err = cl.ListGroups(ctx) // checks the credentials
		}
		if err != nil {
			if errors.Is(err, pbs.ErrAuth) && p.Auth == "token" {
				secretDelete(p.Name, secretLogin)
			}
			return nil, err
		}
		return func(a *app) tea.Cmd {
			a.popTo(1)
			a.conn = c
			a.info("connected to %s", p.URL)
			if p.Datastore != "" {
				return nsScreen(a, p.Datastore, p.Namespace)
			}
			return a.push(datastoresScreen(stores))
		}, nil
	})
}

// updateProfile changes a stored profile and saves the config.
func (a *app) updateProfile(name string, change func(*Profile)) {
	i := slices.IndexFunc(a.cfg.Profiles, func(p Profile) bool { return p.Name == name })
	if i < 0 {
		return
	}
	change(&a.cfg.Profiles[i])
	a.fail(a.cfg.save(a.cfgPath))
}
