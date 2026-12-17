# Copyright 2026 Gentoo Authors
# Distributed under the terms of the GNU General Public License v2

EAPI=8

inherit go-module systemd

DESCRIPTION="AGWPE-to-KISS translation bridge for amateur radio"
HOMEPAGE="https://tncd.dev"

SRC_URI="
	https://github.com/ben-kuhn/${PN}/archive/v${PV}.tar.gz -> ${P}.tar.gz
	https://tncd.dev/distfiles/${P}-deps.tar.xz
"

LICENSE="GPL-3 Apache-2.0 BSD BSD-2 MIT"
SLOT="0"
KEYWORDS="~amd64 ~arm ~arm64 ~riscv ~x86"

IUSE="bluetooth"

BDEPEND=">=dev-lang/go-1.25.13"

RDEPEND="
	acct-user/tncd
	acct-group/tncd
	bluetooth? ( net-wireless/bluez )
"

src_compile() {
	export CGO_ENABLED=0
	ego build -trimpath \
		-ldflags "-s -w -X github.com/ben-kuhn/tncd/v2/internal/version.Version=${PV}" \
		-o tncd ./cmd/tncd
}

src_install() {
	dobin tncd

	insinto /etc
	newins tncd.ini tncd.ini.example

	sed -i \
		-e 's|^User=nobody$|User=tncd|' \
		-e 's|^Group=nobody$|Group=tncd|' \
		tncd.service || die
	systemd_dounit tncd.service

	dodoc README.md
}

pkg_postinst() {
	elog "Copy /etc/tncd.ini.example to /etc/tncd.ini and edit it for your setup."
	if use bluetooth; then
		elog ""
		elog "For Bluetooth support, ensure the tncd user is in the bluetooth"
		elog "group: usermod -a -G bluetooth tncd"
	fi
}
