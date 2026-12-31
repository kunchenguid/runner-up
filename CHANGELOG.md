# Changelog

## [0.1.14](https://github.com/kunchenguid/runner-up/compare/v0.1.13...v0.1.14) (2026-12-31)


### Features

* **agent:** keep a place running through a dropped SSH connection ([74603a8](https://github.com/kunchenguid/runner-up/commit/74603a8a0b64f2ebc8eaed7d137f7eb9e99940ee))
* **agent:** let a Docker place name the Docker network its containers join ([#72](https://github.com/kunchenguid/runner-up/issues/72)) ([bd10c22](https://github.com/kunchenguid/runner-up/commit/bd10c22c0c4b2dad7c4684fdc62e03acd3e92516))
* **coordinator:** gate new jobs on machine free-disk floors ([e7aa894](https://github.com/kunchenguid/runner-up/commit/e7aa894e2d0b94a4fb8281b5042e5b953d826946))
* **coordinator:** hold places back under a machine's live free-memory floor ([#65](https://github.com/kunchenguid/runner-up/issues/65)) ([33d65d9](https://github.com/kunchenguid/runner-up/commit/33d65d976580d6fb91a2e91427e614fdd299b9cf))
* **coordinator:** hold starts while GitHub reports an outage ([#92](https://github.com/kunchenguid/runner-up/issues/92)) ([78e1db5](https://github.com/kunchenguid/runner-up/commit/78e1db5bf55e32c6ff6bd410e6fa7c8adee8f5f3))
* **coordinator:** reserve free disk for each pool's jobs ([792437c](https://github.com/kunchenguid/runner-up/commit/792437c81ec4e2408017badf1939d840425ce54c))
* **coordinator:** stop running VMs below an opt-in free-disk line ([5bbcb4d](https://github.com/kunchenguid/runner-up/commit/5bbcb4d2f67bfa2d796183b6fd04dbc1c37d861f))
* let each machine's own check decide which jobs it takes ([#98](https://github.com/kunchenguid/runner-up/issues/98)) ([ecbbbbc](https://github.com/kunchenguid/runner-up/commit/ecbbbbc41f179e37fbc5741372518c8c710cbe25))
* **plan:** let a pool: or last: rule name several pools, which tie ([#80](https://github.com/kunchenguid/runner-up/issues/80)) ([2b8f214](https://github.com/kunchenguid/runner-up/commit/2b8f214cc834982cd85f207e607b7c1035088716)), closes [#79](https://github.com/kunchenguid/runner-up/issues/79)


### Bug Fixes

* **agent:** run GitHub's runner 2.338.2 ([#87](https://github.com/kunchenguid/runner-up/issues/87)) ([6492014](https://github.com/kunchenguid/runner-up/commit/6492014e2a7f85dc2c82256b707b0c0c3c2ebcfa))
* **config:** reject trailing data after the setup object ([#95](https://github.com/kunchenguid/runner-up/issues/95)) ([db27213](https://github.com/kunchenguid/runner-up/commit/db27213e45e5e0033d6fb45b8748eed39bb9eef0))
* **coordinator:** keep reading workflow runs during REST rate limits ([b53f711](https://github.com/kunchenguid/runner-up/commit/b53f711a134fc7be36ab0dc0eb49829d8f70b0d8))
* **coordinator:** log which job was stopped at maxJobSeconds ([#100](https://github.com/kunchenguid/runner-up/issues/100)) ([ac5925d](https://github.com/kunchenguid/runner-up/commit/ac5925d0919d78c0e2985bbc2143ce12f3e561b6))
* **coordinator:** retry refused runner starts and stop sessions GitHub cannot find ([013cc74](https://github.com/kunchenguid/runner-up/commit/013cc74188985248185732fb86cb52ec212a1960))
* **coordinator:** sign in with gh's current token for the whole session ([#71](https://github.com/kunchenguid/runner-up/issues/71)) ([d9475dd](https://github.com/kunchenguid/runner-up/commit/d9475dde2807f1f45609dd94852e93cd79329067))
* keep a place running through an SSH drop of any length ([d32e4e5](https://github.com/kunchenguid/runner-up/commit/d32e4e56eebe110316cd47eb3e514a098a421383))

## [0.1.13](https://github.com/kunchenguid/runner-up/compare/v0.1.12...v0.1.13) (2026-11-15)


### Features

* **agent:** run a Hyper-V place's jobs in a fresh Windows guest ([cb899b8](https://github.com/kunchenguid/runner-up/commit/cb899b837c5e311541b270d570888cb60e13b578))
* **coordinator:** log why a waiting job has no free place ([61413c0](https://github.com/kunchenguid/runner-up/commit/61413c00464b2e6a9a1976793ab082e8ce961af8))
* **plan:** priority levels for places and machines ([3188c4b](https://github.com/kunchenguid/runner-up/commit/3188c4ba54547f0c35f029834acb96aec21fd4cd))


### Bug Fixes

* **coordinator:** rest a place whose runner fails to start, and stop runners that outlive a finished job ([f522e48](https://github.com/kunchenguid/runner-up/commit/f522e48ccf5dbb299b63a801e1c1c009def42147))

## [0.1.12](https://github.com/kunchenguid/runner-up/compare/v0.1.11...v0.1.12) (2026-11-04)


### Bug Fixes

* **nix:** update Go modules vendorHash for 0.1.11 ([#53](https://github.com/kunchenguid/runner-up/issues/53)) ([a668c46](https://github.com/kunchenguid/runner-up/commit/a668c46e7411b1d568cd6a5ddf237b88d8ae3123))

## [0.1.11](https://github.com/kunchenguid/runner-up/compare/v0.1.10...v0.1.11) (2026-11-04)


### Features

* let runner-up update itself from signed releases ([b036f52](https://github.com/kunchenguid/runner-up/commit/b036f52284a1a93002f1262b685f4436ce8503a1))


### Bug Fixes

* **agent:** hand Docker places the registration on standard input ([0a2b350](https://github.com/kunchenguid/runner-up/commit/0a2b350c83d27fef83175dcbfc264b6ae8a58d6f))
* **cli:** give each command its own flags, clean -h exits and clear errors ([6656084](https://github.com/kunchenguid/runner-up/commit/665608447a8d039e1cf8a56eb64cfa3030f41f74))
* **coordinator:** place outside the lock, split the service, guard place.json ([c2c6c6b](https://github.com/kunchenguid/runner-up/commit/c2c6c6b2eae4ca16c30169e24707c380a29fe154))
* **release:** build static binaries and verify install downloads ([25e7a8f](https://github.com/kunchenguid/runner-up/commit/25e7a8f7edb09dec9e579f2206641c179dfba03f))

## [0.1.10](https://github.com/kunchenguid/runner-up/compare/v0.1.9...v0.1.10) (2026-11-03)


### Features

* **coordinator:** apply a changed setup file in place ([dfcc0b3](https://github.com/kunchenguid/runner-up/commit/dfcc0b34cf4f8dbcd846909e5974fa9cea8dcf41))
* **drain:** pause named places until a named pair of jobs ran there ([1fc1804](https://github.com/kunchenguid/runner-up/commit/1fc1804e5123e06a32c4d11d2a8b36f111b04575))

## [0.1.9](https://github.com/kunchenguid/runner-up/compare/v0.1.8...v0.1.9) (2026-11-03)


### Bug Fixes

* **agent:** read tart guests from the guest kernel, within their size ([a44c2b8](https://github.com/kunchenguid/runner-up/commit/a44c2b849cc77b5c011d0272b0f6076f3e06f63b))

## [0.1.8](https://github.com/kunchenguid/runner-up/compare/v0.1.7...v0.1.8) (2026-11-03)


### Bug Fixes

* **agent:** relay a Windows account job's output while its agent is connected ([fab774a](https://github.com/kunchenguid/runner-up/commit/fab774a210fe6b22cc39486ad1bccbf408d5f5cb))
* **coordinator:** remove a spare runner from its scale set before stopping it ([537afe0](https://github.com/kunchenguid/runner-up/commit/537afe027e820c9445fcca6dea529fca96ec2402))

## [0.1.7](https://github.com/kunchenguid/runner-up/compare/v0.1.6...v0.1.7) (2026-11-03)


### Features

* **agent:** support Apple container Linux guests and pool deprioritization ([447ba5e](https://github.com/kunchenguid/runner-up/commit/447ba5e465a5ea062d89320e5d762e9a68c85391))

## [0.1.6](https://github.com/kunchenguid/runner-up/compare/v0.1.5...v0.1.6) (2026-11-02)


### Features

* **sizing:** size jobs by pool and reserve room ([b819642](https://github.com/kunchenguid/runner-up/commit/b819642338bec3231cd5cca51dd2b63d5eb0f40a))

## [0.1.5](https://github.com/kunchenguid/runner-up/compare/v0.1.4...v0.1.5) (2026-11-01)


### Bug Fixes

* **coordinator:** forget waiting jobs of runs GitHub closed ([6a674bc](https://github.com/kunchenguid/runner-up/commit/6a674bc811436c093e73a3146a28403e2e58d066))

## [0.1.4](https://github.com/kunchenguid/runner-up/compare/v0.1.3...v0.1.4) (2026-10-31)


### Bug Fixes

* **agent:** open the service's pipe with only the runner account's grant ([bb91b36](https://github.com/kunchenguid/runner-up/commit/bb91b364f202f9f89cc925a92bca966737adf5dc))
* **coordinator:** remove an idle runner from its scale set before stopping it ([de65e68](https://github.com/kunchenguid/runner-up/commit/de65e68d9429a34dc12fc59a0caa6d911d060848))

## [0.1.3](https://github.com/kunchenguid/runner-up/compare/v0.1.2...v0.1.3) (2026-10-31)


### Features

* **config:** run each pool's jobs on its own image in a shared place ([b013a47](https://github.com/kunchenguid/runner-up/commit/b013a47af19e83e79201f73a9043db477fecac85))


### Bug Fixes

* **coordinator:** rest a machine whose agent cannot be reached ([4bb6e7f](https://github.com/kunchenguid/runner-up/commit/4bb6e7f2fb7f972612f7e5bd3ac43de2a9022828))

## [0.1.2](https://github.com/kunchenguid/runner-up/compare/v0.1.1...v0.1.2) (2026-10-29)


### Features

* **coordinator:** add queued borrowing of tart places ([0bc347d](https://github.com/kunchenguid/runner-up/commit/0bc347d091a780e46f0cee7b74376af193ef1945))

## [0.1.1](https://github.com/kunchenguid/runner-up/compare/v0.1.0...v0.1.1) (2026-10-29)


### Features

* **plan:** put a pool's jobs first with the pool:NAME order rule ([de81f69](https://github.com/kunchenguid/runner-up/commit/de81f691559fe0fc6e54c934766be3598a78dc56))

## 0.1.0 (2026-10-29)


### Features

* first public release ([dc37c00](https://github.com/kunchenguid/runner-up/commit/dc37c0032fdf110d3687af5d29d9f6281688c277))
