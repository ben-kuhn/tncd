# tncd Gentoo overlay

Modern `go-module` packaging for tncd 2.x:

- `net-misc/tncd` — the daemon (single binary, systemd unit, example config)
- `acct-user/tncd` — service user (member of `dialout`; add to `bluetooth` for BT TNCs)
- `acct-group/tncd` — service group

## Install

```sh
sudo mkdir -p /var/db/repos
sudo git clone --depth 1 https://github.com/ben-kuhn/tncd.git /var/db/repos/tncd-repo
sudo ln -s /var/db/repos/tncd-repo/packaging/gentoo-overlay /var/db/repos/ham-radio

sudo tee /etc/portage/repos.conf/ham-radio.conf <<'EOF'
[ham-radio]
location = /var/db/repos/ham-radio
EOF

sudo emerge --ask net-misc/tncd
```

Enable the `bluetooth` USE flag (`net-misc/tncd bluetooth` in
`/etc/portage/package.use`) for Bluetooth SPP TNCs; tncd talks to BlueZ over
D-Bus. After installing, copy `/etc/tncd.ini.example` to `/etc/tncd.ini`,
edit it, and add `tncd` to the `bluetooth` group if you use a Bluetooth TNC.

## Releasing a new version

1. Add `net-misc/tncd/tncd-<version>.ebuild` for the new tag (drop old ones).
2. Generate the dependency tarball from the tagged tree and copy it to the
   website distfiles directory:

   ```sh
   git worktree add /tmp/tncd-src v<version>
   cd /tmp/tncd-src
   GOMODCACHE="$PWD/go-mod" go mod download -modcacherw
   XZ_OPT='-T0 -9' tar -acf tncd-<version>-deps.tar.xz go-mod
   cp tncd-<version>-deps.tar.xz <tncd-repo>/website/distfiles/
   ```

3. Regenerate `net-misc/tncd/Manifest` with the `DIST` entries (size,
   `BLAKE2B`, `SHA512`) for the GitHub source tarball and the deps tarball.
4. Commit and push; the website workflow publishes `website/distfiles/` to
   `https://tncd.dev/distfiles/`.
