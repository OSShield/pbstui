package main

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func newProfilesScreen(a *app) *listScreen {
	s := &listScreen{name: "profiles", keys: "enter connect · a add · e edit · d delete · q quit",
		header: func() string { return startBanner(a) }}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		switch key {
		case "q":
			return tea.Quit
		case "a":
			return a.push(profileForm(a, s, Profile{Auth: "token"}, false))
		}
		if !ok {
			return nil
		}
		p := it.data.(Profile)
		switch key {
		case "enter", "right", "l":
			a.conn = nil
			return connect(a, p)
		case "e":
			return a.push(profileForm(a, s, p, true))
		case "d":
			return a.push(&confirmScreen{name: "delete", text: fmt.Sprintf("Delete profile %q and its stored secrets?", p.Name),
				yes: func(a *app) tea.Cmd {
					a.cfg.Profiles = slices.DeleteFunc(a.cfg.Profiles, func(q Profile) bool { return q.Name == p.Name })
					for _, k := range secretKinds {
						secretDelete(p.Name, k)
					}
					a.fail(a.cfg.save(a.cfgPath))
					refreshProfiles(a, s)
					return nil
				}})
		}
		return nil
	}
	refreshProfiles(a, s)
	return s
}

// startBanner is the start page's header: the logo, name and version, or
// one line on short terminals.
func startBanner(a *app) string {
	if a.h < 24 {
		return brand() + " " + styleDim.Render(appVersion())
	}
	info := lipgloss.JoinVertical(lipgloss.Left, "", "", "",
		lipgloss.NewStyle().Bold(true).Render("pbstui")+" "+styleDim.Render(appVersion()),
		styleDim.Render("Terminal UI for restoring files from Proxmox Backup Server"))
	return lipgloss.JoinHorizontal(lipgloss.Top, logo(), "   ", info) + "\n"
}

// refreshProfiles syncs the profile list with the config.
func refreshProfiles(a *app, s *listScreen) {
	s.items = nil
	for _, p := range a.cfg.Profiles {
		who := p.User
		if p.Auth == "oidc" {
			who = "realm " + p.Realm
		}
		s.items = append(s.items, item{label: p.Name, detail: fmt.Sprintf("%s · %s %s", p.URL, p.Auth, who), data: p})
	}
	s.cur = min(s.cur, max(len(s.items)-1, 0))
}

func profileForm(a *app, s *listScreen, p Profile, editing bool) *formScreen {
	authField := optionField("Authentication", []string{"token", "password", "oidc"}, p.Auth)
	is := func(kinds ...string) func(*formScreen) bool {
		return func(*formScreen) bool { return slices.Contains(kinds, authField.value()) }
	}
	insecure := "no"
	if p.Insecure {
		insecure = "yes"
	}
	f := &formScreen{name: "profile", fields: []*field{
		newField("Name", p.Name, "my-pbs", false),
		newField("URL", p.URL, "https://pbs.example.com:8007", false),
		authField,
		newField("Token ID", p.User, "user@pbs!tokenname", false),
		newField("User", p.User, "user@pam", false),
		newField("Secret", "", "stored in the keyring or ~/.pbstui.db; empty: keep / ask", true),
		newField("OpenID realm", p.Realm, "realm name", false),
		newField("Redirect URL", p.OIDCRedirect, defaultOIDCRedirect, false),
		newField("Datastore", p.Datastore, "optional: start in this datastore", false),
		newField("Namespace", p.Namespace, "optional: start in this namespace (needs datastore)", false),
		newField("Fingerprint", p.Fingerprint, "empty: verify with system CAs, or ask on connect", false),
		optionField("Skip TLS verify", []string{"no", "yes"}, insecure),
		newField("Key file", p.KeyFile, "optional: encryption key (key.json)", false),
		newField("Master key", p.MasterKeyFile, "optional: RSA master private key (PEM)", false),
	}}
	f.fields[3].when = is("token")
	f.fields[4].when = is("password")
	f.fields[5].when = is("token", "password")
	f.fields[6].when = is("oidc")
	f.fields[7].when = is("oidc")

	f.submit = func(a *app, f *formScreen) tea.Cmd {
		v := func(i int) string { return f.fields[i].value() }
		q := Profile{
			Name: v(0), URL: v(1), Auth: v(2), Realm: v(6), OIDCRedirect: v(7),
			Datastore: v(8), Namespace: strings.Trim(v(9), "/"),
			Fingerprint: v(10), Insecure: v(11) == "yes", KeyFile: v(12), MasterKeyFile: v(13),
		}
		switch q.Auth {
		case "token":
			q.User = v(3)
		case "password":
			q.User = v(4)
		}
		if q.URL != "" && !strings.Contains(q.URL, "://") {
			q.URL = "https://" + q.URL
		}
		if err := validateProfile(a.cfg, q, p.Name, editing); err != nil {
			a.fail(err)
			return nil
		}
		if q.URL != p.URL && q.Fingerprint == p.Fingerprint {
			q.Fingerprint = "" // a new server means a new trust decision
		}
		if editing {
			if q.Name != p.Name {
				secretsMove(p.Name, q.Name)
			}
			i := slices.IndexFunc(a.cfg.Profiles, func(x Profile) bool { return x.Name == p.Name })
			a.cfg.Profiles[i] = q
		} else {
			a.cfg.Profiles = append(a.cfg.Profiles, q)
		}
		if err := a.cfg.save(a.cfgPath); err != nil {
			a.fail(err)
			return nil
		}
		a.popScreen(f)
		refreshProfiles(a, s)
		if secret := f.fields[5].input.Value(); secret != "" && (q.Auth == "token" || q.Auth == "password") {
			return storeSecret(a, q.Name, secretLogin, secret, func(*app) tea.Cmd { return nil })
		}
		return nil
	}
	return f
}

func validateProfile(cfg *Config, q Profile, oldName string, editing bool) error {
	if q.Name == "" {
		return errors.New("name is required")
	}
	for _, p := range cfg.Profiles {
		if p.Name == q.Name && (!editing || q.Name != oldName) {
			return fmt.Errorf("a profile named %q exists", q.Name)
		}
	}
	u, err := url.Parse(q.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("URL must look like https://host:8007")
	}
	if q.Namespace != "" && q.Datastore == "" {
		return errors.New("a namespace needs a datastore")
	}
	switch q.Auth {
	case "token":
		if !strings.Contains(q.User, "!") {
			return errors.New("token ID must look like user@realm!tokenname")
		}
	case "password":
		if !strings.Contains(q.User, "@") {
			return errors.New("user must include the realm, e.g. root@pam")
		}
	case "oidc":
		if q.Realm == "" {
			return errors.New("OpenID realm is required")
		}
		if _, err := url.Parse(q.OIDCRedirect); err != nil {
			return fmt.Errorf("redirect URL: %w", err)
		}
	}
	return nil
}
