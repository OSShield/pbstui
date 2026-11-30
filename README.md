# pbstui
Interactive CLI/TUI for Proxmox Backup Server: browse datastores, namespaces,
backup groups and snapshots, look inside file archives, and restore whole
archives or selected files. Built on [gopbs](https://github.com/osshield/gopbs).

```bash
go install github.com/osshield/pbstui@latest
pbstui                      # config: ~/.config/pbstui/config.json
pbstui --config other.json
```

## Profiles and login
Everything is configured from the TUI (`a` add, `e` edit, `d` delete on the
profile list). Each profile has one login method:

- **API token**: `user@realm!tokenname` plus the token secret.
- **Password**: `user@realm` plus the password. TOTP and recovery-key second
  factors are asked for on login. WebAuthn can't be used from a terminal, so use
  a token for those accounts.
- **OpenID Connect**: the realm name and a redirect URL (default
  `http://127.0.0.1:8765/`), which must be allowed by the identity provider.
  pbstui opens your browser and catches the redirect on that address. On a
  headless host, open the shown URL elsewhere and paste the URL you were
  redirected to.

For credentials limited to part of the server, set the profile's
**Datastore** and, optionally, **Namespace**. pbstui then opens there
directly, without listing datastores, and only shows namespaces below the
configured one.

Secrets (token secrets, passwords, key passphrases) are stored in the OS
keyring (Secret Service, macOS Keychain, Windows Credential Manager). If no
keyring is available, pbstui stores them encrypted (scrypt + AES-GCM) in
`~/.pbstui.db`, with a password you choose the first time you save a secret
and enter on each start (`esc` skips it; secrets are then asked for on
connect). The config file holds no secrets.

Certificates: with an empty fingerprint, a certificate the system trusts is
accepted. Otherwise pbstui shows the SHA-256 fingerprint on first connect and
saves it once you confirm. Compare it with *Dashboard → Show Fingerprint*.

Encrypted backups: set the profile's key file (`key.json`, passphrase asked or
taken from the keyring), or an RSA master key to recover each snapshot's key.

## Browsing and restoring
`enter` opens, `esc` goes back, `/` searches the current list (`↑`/`↓` jump
between matches, `enter` opens the match). In a snapshot:

| key | action |
|---|---|
| `enter` | open an archive or a VM disk image (`*.img.fidx`) |
| `v` | view a blob, data stream or raw disk image |
| `s` | save a blob, data stream or raw disk image to a file |
| `r` / `e` | restore an archive to a directory / export it as `.tar` or `.zip` |

Inside an archive:

| key | action |
|---|---|
| `space` | mark a file or directory |
| `enter`/`v` | open a directory / preview a file (first 256 KiB, hex dump for binary data) |
| `s` | save the file under the cursor |
| `r` | restore the marked entries (or the one under the cursor) into a directory |
| `R` | restore the whole archive |
| `e` | export the marked entries to `.tar` or `.zip` (picked by extension) |

Inside a disk image, pick a partition (or the whole disk when there is no
partition table) and browse its filesystem: `enter` opens a directory or
previews a file, `v` previews, `s` saves a file. ext4, FAT and NTFS
filesystems are readable; LVM, XFS and btrfs are not (yet). The ext4
journal of a snapshot taken while the system ran is replayed in memory, so
recently written files appear as the guest would see them after a reboot. `enter` on a
`.vhdx` file (fixed or dynamic, not differencing) opens the virtual disk
inside it the same way; the VHDX log of an image captured while its VM was
running is replayed in memory. Only the chunks that are actually read are
downloaded, at every level.

Restores keep ownership, permissions, timestamps, xattrs, ACLs and file
capabilities (where the user may set them). They write into a new or empty
directory, unless you choose to restore into a non-empty one. Running
restores show progress and can be cancelled with `esc`.
