# Copyright 2026 Gentoo Authors
# Distributed under the terms of the GNU General Public License v2

EAPI=8

inherit acct-user

DESCRIPTION="User for the tncd AGWPE-to-KISS bridge"
ACCT_USER_ID=-1
ACCT_USER_GROUPS=( tncd dialout )

acct-user_add_deps

KEYWORDS="~amd64 ~arm ~arm64 ~riscv ~x86"
