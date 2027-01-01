# Changelog

## [0.4.0](https://github.com/kvanzuijlen/fleet/compare/v0.3.1...v0.4.0) (2027-01-01)


### Features

* **mcp:** support commands string array in run_command ([882ce65](https://github.com/kvanzuijlen/fleet/commit/882ce65e368c44b009e50ded13ced74961c3afa4))


### Bug Fixes

* **ci:** guard empty release-please pr output in release workflow ([5d1a55c](https://github.com/kvanzuijlen/fleet/commit/5d1a55c7d7adb377cdbae3779a0189b68c2ef5b0))

## [0.3.1](https://github.com/kvanzuijlen/fleet/compare/v0.3.0...v0.3.1) (2026-12-28)


### Bug Fixes

* **ha-addon:** allow s6-overlay v3 paths and capabilities in AppArmor profile ([b94e931](https://github.com/kvanzuijlen/fleet/commit/b94e9317c64519987647964411e5b5e6aaa3f2d0))

## [0.3.0](https://github.com/kvanzuijlen/fleet/compare/v0.2.0...v0.3.0) (2026-12-28)


### Features

* **mcp:** make job cards clickable and add command expand/copy controls ([60e5e96](https://github.com/kvanzuijlen/fleet/commit/60e5e96603fbac502610df684fa0b592cbcc3a00))
* **ui:** show full job command with expand and copy in Fleet Hub ([9aa7383](https://github.com/kvanzuijlen/fleet/commit/9aa738327d15f0dc278ae99711848aec130d77d1))

## [0.2.0](https://github.com/kvanzuijlen/fleet/compare/v0.1.0...v0.2.0) (2026-12-28)


### Features

* **daemon:** add local user service management (install, uninstall, status) ([7b5a59d](https://github.com/kvanzuijlen/fleet/commit/7b5a59dfb735a208efdfea6cedc199c756ddb809))
* **ha-addon:** add AppArmor profile and least-privilege hardening for 8/8 rating ([82725f8](https://github.com/kvanzuijlen/fleet/commit/82725f86b4be450809b6d9d24d3d414e13d4af23))
* **mcp:** add Material You MCP Apps for devices and jobs with side-pane entrypoints ([8d0373a](https://github.com/kvanzuijlen/fleet/commit/8d0373a59bf1409bef713fcd9b4b219c719b5cfe))


### Bug Fixes

* **deps:** update dependency @modelcontextprotocol/ext-apps to v2 ([#13](https://github.com/kvanzuijlen/fleet/issues/13)) ([6abc010](https://github.com/kvanzuijlen/fleet/commit/6abc01051527ba41b625ab703f145d06aa0f9545))
* **deps:** update go dependencies ([#12](https://github.com/kvanzuijlen/fleet/issues/12)) ([0fb9fcb](https://github.com/kvanzuijlen/fleet/commit/0fb9fcbb7ef805d8ed0ce4956c2a2db5e3a1dee8))
* **mcp:** keep isError false on non-zero run_command exits ([f60598f](https://github.com/kvanzuijlen/fleet/commit/f60598fe8b4b81764976b50bdc51a49691af3929))


### Performance

* **sync:** cache file SHA-256 digests by stat metadata ([cf913e8](https://github.com/kvanzuijlen/fleet/commit/cf913e879d4800f6000dbabace584f458e53211e))


### Documentation

* document daemon service commands, interactive MCP Apps, and SQLite WAL safety ([885d310](https://github.com/kvanzuijlen/fleet/commit/885d3109cad5f649d69990b93ccff91d9819aeca))

## 0.1.0 (2026-12-27)


### Features

* initial fleet release (CLI, daemon, MCP server, web UI, HA app, docs) ([b79f5fc](https://github.com/kvanzuijlen/fleet/commit/b79f5fcbd0e15471beaa1d4181c8d9073332dd83))


### Bug Fixes

* **ci:** guard st.Bsize for gosec G115 and configure v-only release-please tags ([f537d6e](https://github.com/kvanzuijlen/fleet/commit/f537d6e8fa98261b60fa0c1d34ebff76a557b28b))
* **deps:** bump golang.org/x/net to v0.64.0 and add My Home Assistant badge ([3300fa6](https://github.com/kvanzuijlen/fleet/commit/3300fa61d0365e32796fba1c923aa2c78af780e0))
