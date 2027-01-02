# Changelog

## [0.31.0](https://github.com/tehomio/lotan/compare/v0.30.0...v0.31.0) (2027-01-02)


### Features

* **hubui:** separate watcher-runner clients from build workers ([#1016](https://github.com/tehomio/lotan/issues/1016)) ([f251b0b](https://github.com/tehomio/lotan/commit/f251b0b196aad91edce4ad103d92d2cf6350d1c1))


### Bug Fixes

* **closeout:** reconcile stale epic release-failed stage on main success ([#1017](https://github.com/tehomio/lotan/issues/1017)) ([b2badc9](https://github.com/tehomio/lotan/commit/b2badc9bf22c2bf589b0568f146820da083999e8))
* **disk:** prune dead pytest-* sessions and handle uv lock contention ([#1019](https://github.com/tehomio/lotan/issues/1019)) ([3902a92](https://github.com/tehomio/lotan/commit/3902a92295aa882a657a4c229bbe8656292e15ad))
* **hubdispatch:** skip acceptance dispatch for merged epic closeouts ([#1018](https://github.com/tehomio/lotan/issues/1018)) ([272d1c3](https://github.com/tehomio/lotan/commit/272d1c3e916447b6e4f4cb251dd84a2f69340102))
* **hubdispatch:** wire deploy leases and approval-scoped Vault elevation ([#1015](https://github.com/tehomio/lotan/issues/1015)) ([1eb9d77](https://github.com/tehomio/lotan/commit/1eb9d77cb8bb44650b741ff9c3c3e08200cfcb90))
* **hubsupervisor:** re-verify merged failed release PRs after rerun ([#1013](https://github.com/tehomio/lotan/issues/1013)) ([4ab5f97](https://github.com/tehomio/lotan/commit/4ab5f977a125cba6c58ecc3b47dafe756cecf179))
* **lotan-server:** embed time/tzdata for IANA timezones in minimal images ([#1011](https://github.com/tehomio/lotan/issues/1011)) ([49da1dd](https://github.com/tehomio/lotan/commit/49da1ddfb511a4b4174534a154ea7d07d48a5b63))
* **releaseplan:** honor [release.pipeline].staging_required_for ([#1014](https://github.com/tehomio/lotan/issues/1014)) ([0363a9f](https://github.com/tehomio/lotan/commit/0363a9f007f6e691cb2be259f165345377f47f03))
* **supervisorrun:** wait for queued wake before settling in triage test ([#1020](https://github.com/tehomio/lotan/issues/1020)) ([6f05ae7](https://github.com/tehomio/lotan/commit/6f05ae70a811938707dd189a2b90e1c9239c4b67))

## [0.30.0](https://github.com/tehomio/lotan/compare/v0.29.0...v0.30.0) (2026-12-31)


### Features

* **6e8w6:** [epic] Full agy worker orchestration & dynamic multi-harness fleet (agy-full-orchestration) ([#954](https://github.com/tehomio/lotan/issues/954)) ([9ac8641](https://github.com/tehomio/lotan/commit/9ac86414dc88be8976ef973c973aef8e22d1e376))
* **8hcu0:** Incident Response Watcher: unified alerts patrol, pluggable providers, approval-gated Tier 1 remediation, SRE correlation & self-hosted DevEx ([#944](https://github.com/tehomio/lotan/issues/944)) ([f27e7f2](https://github.com/tehomio/lotan/commit/f27e7f2b5f2a6a09409b5374d5d1e8d470878463))
* **antx:** [epic] Monitor Signal-to-Noise, sev1 Calibration & Operator Approval Fatigue Reduction ([#1009](https://github.com/tehomio/lotan/issues/1009)) ([f53c667](https://github.com/tehomio/lotan/commit/f53c667b9e730dfe02916a67a5ebe985be1c0308))
* **hub:** report queued state on pending release-pr-merge approvals ([#990](https://github.com/tehomio/lotan/issues/990)) ([c009e48](https://github.com/tehomio/lotan/commit/c009e48768794a7b257521a94896cc0434020e4b))
* **skilleval:** durable eval evidence, cost estimate, epic budgets ([#902](https://github.com/tehomio/lotan/issues/902)) ([0170b34](https://github.com/tehomio/lotan/commit/0170b349d576e3c17653d5fef5ba4e3e518da633))
* **skills:** add lotan-agent-army-performance-review skill ([#991](https://github.com/tehomio/lotan/issues/991)) ([2fe6321](https://github.com/tehomio/lotan/commit/2fe63210468291a518b89294629c70afdeaced4d))
* **tx8e4:** [epic] OpenSpec standard suite, dual-mode spec enforcement & Lotan spec migration (spec-standard-suite) ([#956](https://github.com/tehomio/lotan/issues/956)) ([a3a0c54](https://github.com/tehomio/lotan/commit/a3a0c543fca42e7a19a68811079211272bbdff95))


### Bug Fixes

* **hub:** refresh per-lease Vault tokens and show repo name in prompts ([#982](https://github.com/tehomio/lotan/issues/982)) ([7a16a15](https://github.com/tehomio/lotan/commit/7a16a1556abc04f4f45d907e77f591542d118bd0))
* **skilleval:** count provider-refused eval trials and allow recorded human waivers (lotan-q81xw.10) ([#960](https://github.com/tehomio/lotan/issues/960)) ([3b22cb1](https://github.com/tehomio/lotan/commit/3b22cb1bedb5448eb4e22572fe672b4c748fc1ae))
* **skills:** repair lotan-defect-fix and lotan-defect-retro evals ([#1005](https://github.com/tehomio/lotan/issues/1005)) ([4ded6aa](https://github.com/tehomio/lotan/commit/4ded6aa636546e3e5841e899de625c152ee62ac3))
* **spectrace:** surface scanner errors and fix spec checker edge cases ([#1006](https://github.com/tehomio/lotan/issues/1006)) ([eb05fb9](https://github.com/tehomio/lotan/commit/eb05fb9cb6bec50f23b8fb4e3939f62e6fc5eff4))

## [0.29.0](https://github.com/tehomio/lotan/compare/v0.28.1...v0.29.0) (2026-12-28)


### Features

* **supervisor:** green-gate resume, no-fix-needed, approved PR hand-over and owner decisions (lotan-m2s7a) ([#914](https://github.com/tehomio/lotan/issues/914)) ([b47fcbe](https://github.com/tehomio/lotan/commit/b47fcbe310028cac7e51c7e08120dfa88395b65c))
* **supervisor:** pr ready action to mark a handed-over draft PR ready for review ([#897](https://github.com/tehomio/lotan/issues/897)) ([0c3351f](https://github.com/tehomio/lotan/commit/0c3351f5489588b002030152945401824f2152c7))


### Bug Fixes

* **adapters:** publish all core skills and workflows to the agy plugin ([#911](https://github.com/tehomio/lotan/issues/911)) ([52eeeb0](https://github.com/tehomio/lotan/commit/52eeeb09e8b86b845dcc04c11f14e646341ed26e))
* **conductor:** count agy-fallback Claude panes toward anthropic throttle cap and surface hold to hub (lotan-q81xw.6) ([#909](https://github.com/tehomio/lotan/issues/909)) ([e3f0fe1](https://github.com/tehomio/lotan/commit/e3f0fe176f1e0bde744e506af0a619ef35a7633c))
* **hub:** let release control qualify the release PR and start Flux's rollout checks itself ([#889](https://github.com/tehomio/lotan/issues/889)) ([f7d9d62](https://github.com/tehomio/lotan/commit/f7d9d62386e7697bb1342d71f1bd4fb3a02291d0))
* **hub:** let the supervisor continue a release run whose failed gate is green now (lotan-q81xw.19) ([#899](https://github.com/tehomio/lotan/issues/899)) ([3838e8f](https://github.com/tehomio/lotan/commit/3838e8f50a89699b3856b13fafd2add4aa5df285))
* **supervisor:** keep renovate-fix beads non-merging and gate live majors ([#916](https://github.com/tehomio/lotan/issues/916)) ([912a7e2](https://github.com/tehomio/lotan/commit/912a7e25327a3949af66ea6fe88f965276786ab7))
* **supervisor:** stop start-up recycle loop, persist pending wakes and report degraded status ([#896](https://github.com/tehomio/lotan/issues/896)) ([2ff2124](https://github.com/tehomio/lotan/commit/2ff2124846e7e2d241a3ae8712b80a14cbe446a3))
* **supervisor:** surface all worker questions and owner decisions ([#887](https://github.com/tehomio/lotan/issues/887)) ([2eb7d01](https://github.com/tehomio/lotan/commit/2eb7d0181d696eb03679996485ae339acbe6d953))

## [0.28.1](https://github.com/tehomio/lotan/compare/v0.28.0...v0.28.1) (2026-12-26)


### Bug Fixes

* **hubvault:** compare Vault reader_policy names case-insensitively ([#892](https://github.com/tehomio/lotan/issues/892)) ([8998a20](https://github.com/tehomio/lotan/commit/8998a2055fbc2e941b85ec3f6cb285c9cc807c77))
* **hubvault:** map seed-path vault 403 to policy-denied ([#891](https://github.com/tehomio/lotan/issues/891)) ([6f24564](https://github.com/tehomio/lotan/commit/6f2456441ec15bbeef01a8046c91e304e25c5f90))
* **worker:** keep agents from overwriting the operator's ~/.vault-token ([#883](https://github.com/tehomio/lotan/issues/883)) ([90b07b7](https://github.com/tehomio/lotan/commit/90b07b7a3bb3bb57cb408ca707182fb77de537b0))

## [0.28.0](https://github.com/tehomio/lotan/compare/v0.27.3...v0.28.0) (2026-12-25)


### Features

* **p129y:** [epic] Hub-mediated Vault pre-flight probes & autonomous mechanical secret seeding (hub-vault-preflight-seeding) ([#875](https://github.com/tehomio/lotan/issues/875)) ([8b43ac0](https://github.com/tehomio/lotan/commit/8b43ac04beadf23be6c13aabe1be5a962b9979f7))

## [0.27.3](https://github.com/tehomio/lotan/compare/v0.27.2...v0.27.3) (2026-12-25)


### Bug Fixes

* **hub:** keep approved security rotations alive past the request ([#877](https://github.com/tehomio/lotan/issues/877)) ([fd1603e](https://github.com/tehomio/lotan/commit/fd1603ee785e6c80bb15f576b5000bd7fee646d3))

## [0.27.2](https://github.com/tehomio/lotan/compare/v0.27.1...v0.27.2) (2026-12-25)


### Bug Fixes

* **ci:** normalize Tier-1 gate with a suite-like probe and drop the retry ([#866](https://github.com/tehomio/lotan/issues/866)) ([6e09dee](https://github.com/tehomio/lotan/commit/6e09deefee67b7c6432038bc95e7d8c11a5d9954))
* **hub:** close the admin-only answer review of [#859](https://github.com/tehomio/lotan/issues/859) ([#872](https://github.com/tehomio/lotan/issues/872)) ([862a32c](https://github.com/tehomio/lotan/commit/862a32c33872fe485fa799f2a75ff728d418ed2b))
* **release-control:** harden soak probes and hub-lost escalation ([#846](https://github.com/tehomio/lotan/issues/846)) ([a89abd4](https://github.com/tehomio/lotan/commit/a89abd46b2ce708ea5b01943ee77ba8a1bfb6cdd))

## [0.27.1](https://github.com/tehomio/lotan/compare/v0.27.0...v0.27.1) (2026-12-25)


### Bug Fixes

* **ci,itest:** consolidate Tier-1 suite and add wall-clock retry ([#857](https://github.com/tehomio/lotan/issues/857)) ([cd3e235](https://github.com/tehomio/lotan/commit/cd3e235f1ab187cfe23a85823a488a1f3588cc7b))
* **hub:** close OIDC sign-in review round two ([#859](https://github.com/tehomio/lotan/issues/859)) ([48b02be](https://github.com/tehomio/lotan/commit/48b02beba85231e56ec6e45d7bcce3a0e0796e33))
* **release-control:** keep plan state on unfreeze, never lose a resume, keep hold owners across hubs, gate minClientVersion on live rollout ([#844](https://github.com/tehomio/lotan/issues/844)) ([02ed5e0](https://github.com/tehomio/lotan/commit/02ed5e02803d568ef2aa6016b7b663e493aecd3e))
* **release-control:** replace closed rollout PRs and re-baseline resumed soaks ([#861](https://github.com/tehomio/lotan/issues/861)) ([9f9698b](https://github.com/tehomio/lotan/commit/9f9698b856d448d511837859db3dd02f224155c6))

## [0.27.0](https://github.com/tehomio/lotan/compare/v0.26.0...v0.27.0) (2026-12-25)


### Features

* **rmmq:** [epic] Practical Security Hygiene: AppSec Review, Urgent CVE Triage & Hybrid Credential Rotation (appsec-review-and-cve-triage) ([#793](https://github.com/tehomio/lotan/issues/793)) ([c0362bb](https://github.com/tehomio/lotan/commit/c0362bbf5f05138c3d5d30e2414813ec6fb43457))

## [0.26.0](https://github.com/tehomio/lotan/compare/v0.25.0...v0.26.0) (2026-12-24)


### Features

* **releasesoak:** configured URL/workflow soak probes (lotan-8fzqm) ([#835](https://github.com/tehomio/lotan/issues/835)) ([dfb47f6](https://github.com/tehomio/lotan/commit/dfb47f665070739e5fed986a1db2af4c3a55801e))
* **supervisor:** escalate hub loss during rollout with revert command ([#836](https://github.com/tehomio/lotan/issues/836)) ([4db5a3e](https://github.com/tehomio/lotan/commit/4db5a3e9e75a292d81b8216c2829f5518b3e5232))


### Bug Fixes

* **hubserver:** answer the supervisor's scoped token on skill reads ([#832](https://github.com/tehomio/lotan/issues/832)) ([f843a5a](https://github.com/tehomio/lotan/commit/f843a5aace7c378398cb296ac4998199ee01c10c))

## [0.25.0](https://github.com/tehomio/lotan/compare/v0.24.0...v0.25.0) (2026-12-24)


### Features

* **cxpa7:** [epic] Supervisor release control (supervisor-release-control) ([#829](https://github.com/tehomio/lotan/issues/829)) ([dd1d1a2](https://github.com/tehomio/lotan/commit/dd1d1a211f9459340c1683461bac05ee72be0c9a))


### Bug Fixes

* **ci:** normalise Tier-1 itest gate by a parallel runner probe ([#825](https://github.com/tehomio/lotan/issues/825)) ([242201f](https://github.com/tehomio/lotan/commit/242201f5e009c8b6382cb1b217beacb5e402b922))
* **hubserver:** close OIDC sign-in security review findings (lotan-dd55p) ([#819](https://github.com/tehomio/lotan/issues/819)) ([7bbfcfd](https://github.com/tehomio/lotan/commit/7bbfcfd69b6fe88d91c09be3a44bb67055e3ba96))
* **supervisorflows:** never auto-drain a no-auto blocker ([#830](https://github.com/tehomio/lotan/issues/830)) ([25d0745](https://github.com/tehomio/lotan/commit/25d0745293c00812d13f2f64250ab9d8c2f85cae))

## [0.24.0](https://github.com/tehomio/lotan/compare/v0.23.1...v0.24.0) (2026-12-24)


### Features

* **61j9y:** [epic] Hub sign-in through OpenID Connect (hub-oidc-login) ([#800](https://github.com/tehomio/lotan/issues/800)) ([7cf828b](https://github.com/tehomio/lotan/commit/7cf828bc4866a421b989ca868136272f8eb054af))

## [0.23.1](https://github.com/tehomio/lotan/compare/v0.23.0...v0.23.1) (2026-12-24)


### Bug Fixes

* **config:** close the lotan-3yyzy acceptance-run user-scope gaps (lotan-erz3r) ([#778](https://github.com/tehomio/lotan/issues/778)) ([cd33cf0](https://github.com/tehomio/lotan/commit/cd33cf010f025350433114c1725bbefb8ab55b5d))
* **config:** watch and pre-check the overlay config layers ([#779](https://github.com/tehomio/lotan/issues/779)) ([ed77de7](https://github.com/tehomio/lotan/commit/ed77de77745893737567037c619543c8be7595dc))
* **deploy:** close blanket deploy grant fail-open edges (lotan-cn0uc) ([#784](https://github.com/tehomio/lotan/issues/784)) ([e46f4c7](https://github.com/tehomio/lotan/commit/e46f4c79aa31348f6f883be52617509db5099c81))
* **hubforge:** name GitHub's merge blockers on blocked PRs ([#783](https://github.com/tehomio/lotan/issues/783)) ([ca40fa5](https://github.com/tehomio/lotan/commit/ca40fa582ab7c93ee5d96ef0fb282bf139275c51))
* **hubserver:** close three blanket deploy grant bypasses (lotan-r8fj3) ([#805](https://github.com/tehomio/lotan/issues/805)) ([289d748](https://github.com/tehomio/lotan/commit/289d7486164cbeb27e33695defdb664be7b399fd))
* **hubstore:** serialize Postgres migrations with an advisory lock ([#791](https://github.com/tehomio/lotan/issues/791)) ([f84a2dd](https://github.com/tehomio/lotan/commit/f84a2dd29ac41273605fe92c11b069949fae8b4f))
* **hubsupervisor:** unique defect event id per deploy-regression report ([#789](https://github.com/tehomio/lotan/issues/789)) ([ac32181](https://github.com/tehomio/lotan/commit/ac32181b6a0c069f83eab228bfa734949cd54680))
* **rc:** generate embedded files before the golden replay in a fresh checkout ([#785](https://github.com/tehomio/lotan/issues/785)) ([35b725d](https://github.com/tehomio/lotan/commit/35b725d540957f8cd3a1690204869f8ab5e5cb1d))
* **rc:** let the lotan-wyzs replay pass with bd init auto-commit ([#795](https://github.com/tehomio/lotan/issues/795)) ([03e669b](https://github.com/tehomio/lotan/commit/03e669bdb4fbaa39cf75b43377ec34923ec24caa))
* **rc:** pass the RC sandbox's live_ui and golden_tier_a stages in CI (lotan-fy738) ([#801](https://github.com/tehomio/lotan/issues/801)) ([6904b44](https://github.com/tehomio/lotan/commit/6904b44aa911480a91db5fb80b290ad8cf724454))
* **scheduler:** count off-screen work before the spawn-budget backstop parks a pane ([#780](https://github.com/tehomio/lotan/issues/780)) ([02df5fb](https://github.com/tehomio/lotan/commit/02df5fbc0d0003184becff95a3816c7c05bafb03))
* **scheduler:** hand back stranded claims and hub-held releases ([#788](https://github.com/tehomio/lotan/issues/788)) ([01d527e](https://github.com/tehomio/lotan/commit/01d527ece086ea284685d2771ec9c39a9887efa9))
* **scheduler:** record drain_epic on run.revived ([#792](https://github.com/tehomio/lotan/issues/792)) ([b070027](https://github.com/tehomio/lotan/commit/b0700274fd1c705440dd04d7802bddd10394a9ad))
* **supervisor:** nothing serious goes silent (lotan-e0sn4) ([#804](https://github.com/tehomio/lotan/issues/804)) ([825b9fa](https://github.com/tehomio/lotan/commit/825b9fa95d463bfacfb641a0c5562db0d39fc4f5))
* **supervisor:** page a person only for sev1 escalations (lotan-9zk3e) ([#796](https://github.com/tehomio/lotan/issues/796)) ([8764b91](https://github.com/tehomio/lotan/commit/8764b913d926e2e187490d399f3ea48fd3e92247))

## [0.23.0](https://github.com/tehomio/lotan/compare/v0.22.0...v0.23.0) (2026-12-24)


### Features

* **l18ck:** Session handoff skill (lotan-session-handoff) ([#628](https://github.com/tehomio/lotan/issues/628)) ([9bf8e22](https://github.com/tehomio/lotan/commit/9bf8e22fc9a01a2d2ad8e3ceb8780d96d46b77ab))
* **q1xvd:** Repo-level blanket deploy authorization ([#685](https://github.com/tehomio/lotan/issues/685)) ([39de238](https://github.com/tehomio/lotan/commit/39de23804b21d39e357356071dd748cefe79655a))
* **skilleval:** reuse passing results for unchanged skills (lotan-vt6j8) ([#765](https://github.com/tehomio/lotan/issues/765)) ([ecbb21d](https://github.com/tehomio/lotan/commit/ecbb21ddd64fe482d32688ffec7ad3ab0af0d2e2))


### Bug Fixes

* **c1r5e:** migrate the user layout before hub worker config checks ([#764](https://github.com/tehomio/lotan/issues/764)) ([003d410](https://github.com/tehomio/lotan/commit/003d4101c2bb528e7630c06f0579282921434e4a))
* **harness:** keep reviewers off google-ai-ultra while fallback latched ([#772](https://github.com/tehomio/lotan/issues/772)) ([d65c8e0](https://github.com/tehomio/lotan/commit/d65c8e0eb4bd104415db5dbe4b16549ba13936d4))
* **install:** freeze the legacy payload digest list at v0.21.0 ([#768](https://github.com/tehomio/lotan/issues/768)) ([f2a3f6d](https://github.com/tehomio/lotan/commit/f2a3f6d476f20922e03afa46137592707157e8ea))

## [0.22.0](https://github.com/tehomio/lotan/compare/v0.21.0...v0.22.0) (2026-12-24)


### Features

* **3yyzy:** [epic] User scope is the default Lotan install for every repository except tehomio/lotan (user-scope-default-install) ([#753](https://github.com/tehomio/lotan/issues/753)) ([f282bb2](https://github.com/tehomio/lotan/commit/f282bb26881a66664ec0f7fb92b4e8875890d083))


### Bug Fixes

* **devops:** correct standalone run time and add archived factory velocity ([#750](https://github.com/tehomio/lotan/issues/750)) ([b5d48f5](https://github.com/tehomio/lotan/commit/b5d48f5ffa29efcb17e25442b28abbf082755047))
* **devops:** export all 18 hub DevOps metrics; keep stored ingests 200 ([#751](https://github.com/tehomio/lotan/issues/751)) ([4ad4c7b](https://github.com/tehomio/lotan/commit/4ad4c7b769acb17de52da92d696b616ba6b46e15))

## [0.21.0](https://github.com/tehomio/lotan/compare/v0.20.4...v0.21.0) (2026-12-24)


### Features

* **6yid:** [epic] DevOps Velocity Monitoring, Statistical Regression Detection & Self-Healing (devops-velocity-self-healing) ([#746](https://github.com/tehomio/lotan/issues/746)) ([d101c96](https://github.com/tehomio/lotan/commit/d101c964c7cd09b845a21ca5c141c3480399b9c1))


### Bug Fixes

* **hub:** keep a supervisor's scope when an all-repo admin heartbeats it ([#743](https://github.com/tehomio/lotan/issues/743)) ([e0379ba](https://github.com/tehomio/lotan/commit/e0379ba4947d4a3b893fa011d37406cc2e835193))

## [0.20.4](https://github.com/tehomio/lotan/compare/v0.20.3...v0.20.4) (2026-12-24)


### Bug Fixes

* **hub:** enforce scoped admin token repo scope on every hub route ([#740](https://github.com/tehomio/lotan/issues/740)) ([6dee2e6](https://github.com/tehomio/lotan/commit/6dee2e6b5d1a553c372cc66d437879f6efcc8c6d))

## [0.20.3](https://github.com/tehomio/lotan/compare/v0.20.2...v0.20.3) (2026-12-23)


### Bug Fixes

* **adapters:** grant Miro MCP tools only to the Miro sync persona ([#731](https://github.com/tehomio/lotan/issues/731)) ([78a1537](https://github.com/tehomio/lotan/commit/78a1537a42043e97758b12921453cb60d1616907))
* **ci:** normalize the Tier-1 wall-clock by a same-runner speed probe ([#736](https://github.com/tehomio/lotan/issues/736)) ([9e988fb](https://github.com/tehomio/lotan/commit/9e988fb083bd9d9263ac44460a4a77117a6f028b))
* **hub:** close Phase 1 release-owner and actor-name gaps ([#733](https://github.com/tehomio/lotan/issues/733)) ([953e9d5](https://github.com/tehomio/lotan/commit/953e9d5308389bbe6a217a7745ab4357761ec8f9))

## [0.20.2](https://github.com/tehomio/lotan/compare/v0.20.1...v0.20.2) (2026-12-23)


### Bug Fixes

* **adapters:** grant Miro MCP tools to architecture-documenter under Pi ([#728](https://github.com/tehomio/lotan/issues/728)) ([1e6780f](https://github.com/tehomio/lotan/commit/1e6780fd1d3e13c923e1d6b5183f2b1742042e7f))
* **evals:** stop scope-review git stub leak and accept any git diff read ([#730](https://github.com/tehomio/lotan/issues/730)) ([64d6a36](https://github.com/tehomio/lotan/commit/64d6a3666d6728d63e297153e520b8e337cb00de))
* **release:** close the nine release pipeline gaps waived for 0.20.0 ([#723](https://github.com/tehomio/lotan/issues/723)) ([f775fea](https://github.com/tehomio/lotan/commit/f775feab4166d5b32d673cd4bb93f24087f7ff8b))
* **supervisorflows:** defer defect attribution on unreadable soak list ([#729](https://github.com/tehomio/lotan/issues/729)) ([845f012](https://github.com/tehomio/lotan/commit/845f012338f760792f97c8579adb48c9a495a443))

## [0.20.1](https://github.com/tehomio/lotan/compare/v0.20.0...v0.20.1) (2026-12-23)


### Bug Fixes

* **disk:** keep in-use Go build-cache entries during trims ([#711](https://github.com/tehomio/lotan/issues/711)) ([c7d066c](https://github.com/tehomio/lotan/commit/c7d066c8df90ab9f8ceb7000d68326f6dc2abcf2))
* **drainstatus:** apply blocks on the drained epic to drain progress (lotan-si3oh) ([#717](https://github.com/tehomio/lotan/issues/717)) ([007f1bc](https://github.com/tehomio/lotan/commit/007f1bcfa40324079d4fea5a56e5276f7ba18f24))
* **hub:** clone hub mirrors in the background with their own timeout ([#714](https://github.com/tehomio/lotan/issues/714)) ([7c529e5](https://github.com/tehomio/lotan/commit/7c529e5ca8b9f267f371032f22f6cf8e77e0c65d))
* **hub:** enforce admin token repo scope on approval decide and list ([#716](https://github.com/tehomio/lotan/issues/716)) ([aa9b1d5](https://github.com/tehomio/lotan/commit/aa9b1d5f123f4d5f9cce357c364d007fca670f7b))
* **skills:** make the six failing skills pass their evals ([#713](https://github.com/tehomio/lotan/issues/713)) ([817a5a0](https://github.com/tehomio/lotan/commit/817a5a06a279759a013bb4a7cf217a0d13fd413e))
* **supervisor:** escalate once when an alert source is unusable ([#720](https://github.com/tehomio/lotan/issues/720)) ([45cf34a](https://github.com/tehomio/lotan/commit/45cf34ae0de1ee3dec201306305be5886668d272))

## [0.20.0](https://github.com/tehomio/lotan/compare/v0.19.0...v0.20.0) (2026-12-23)


### Features

* **xc5p6:** [epic] End-to-End Agentic Release Pipeline & Golden Bug-Bead Regression Suite (agentic-release-pipeline) ([#689](https://github.com/tehomio/lotan/issues/689)) ([398e4a7](https://github.com/tehomio/lotan/commit/398e4a7b925f9c2217377f73337042924e09aafb))


### Bug Fixes

* **skilleval:** absolutize relative --plan so package-path graders resolve (lotan-h5a71) ([#706](https://github.com/tehomio/lotan/issues/706)) ([df6c0b6](https://github.com/tehomio/lotan/commit/df6c0b694a6a254bedf29ccce66bf7ce08ac8e4e))
* **supervisorflows:** carry alerts source target_repo in mcp poll wake ([#709](https://github.com/tehomio/lotan/issues/709)) ([12ef18c](https://github.com/tehomio/lotan/commit/12ef18c8291871bf1a84bc83d39d2f00edab3435))

## [0.19.0](https://github.com/tehomio/lotan/compare/v0.18.0...v0.19.0) (2026-12-23)


### Features

* **1k5ri:** [epic] Supervisor identity and release ownership (supervisor-identity-and-release-ownership) ([#631](https://github.com/tehomio/lotan/issues/631)) ([9f9db61](https://github.com/tehomio/lotan/commit/9f9db613c5b6a7cfd8cf2656202a988fa65d3a81))


### Bug Fixes

* **hubsupervisor:** append auto-admitted blockers at nextDrainRank ([#677](https://github.com/tehomio/lotan/issues/677)) ([49082aa](https://github.com/tehomio/lotan/commit/49082aa914b34f17924c71f44aa586eb5393e5d4))
* **hubsupervisor:** follow up pr-sync-conflicts-only advisory gaps ([#683](https://github.com/tehomio/lotan/issues/683)) ([4deadfa](https://github.com/tehomio/lotan/commit/4deadfa7616aea595f5021e41a411d289cc0ee02))
* **refresh:** skip main-sync on disjoint dirty files and add circuit breaker ([#682](https://github.com/tehomio/lotan/issues/682)) ([727c99c](https://github.com/tehomio/lotan/commit/727c99c4101deda82b51a6cad29438635998e055))

## [0.18.0](https://github.com/tehomio/lotan/compare/v0.17.1...v0.18.0) (2026-12-23)


### Features

* **workflows:** run lotan-qa-verify during epic acceptance ([#664](https://github.com/tehomio/lotan/issues/664)) ([ac05031](https://github.com/tehomio/lotan/commit/ac050314e060106a577a80691f807cff3a236933))


### Bug Fixes

* **o4mn6:** Epic: pr-sync-conflicts-only Sync PR Branches Only on Merge Conflicts ([#639](https://github.com/tehomio/lotan/issues/639)) ([797a4f7](https://github.com/tehomio/lotan/commit/797a4f7c1f4aaf2ae049626f4e240640a89f9c74))
* **qa:** isolate QA probes from the live scheduler and Go cache ([#672](https://github.com/tehomio/lotan/issues/672)) ([fa969d7](https://github.com/tehomio/lotan/commit/fa969d7472370fadb8c9b147407dc0e2d8bb3e5c))
* **skills:** widen docs-arch-miro-sync no-op eval regex ([#667](https://github.com/tehomio/lotan/issues/667)) ([13d31a6](https://github.com/tehomio/lotan/commit/13d31a655b7c942d78409e890720043f85cd3f78))

## [0.17.1](https://github.com/tehomio/lotan/compare/v0.17.0...v0.17.1) (2026-12-23)


### Bug Fixes

* **closeout:** treat held action_required runs as pending, not CI failure ([#634](https://github.com/tehomio/lotan/issues/634)) ([511bcb3](https://github.com/tehomio/lotan/commit/511bcb318b98130cbdd837ac9a61da022354a9f6))
* deploys run only from the default branch or CI ([#610](https://github.com/tehomio/lotan/issues/610)) ([4a415c7](https://github.com/tehomio/lotan/commit/4a415c7a3f60d564594fca1ebad5fca77747e91a))
* **disk:** bound uv cache prune lock wait and tick reclaim time ([#632](https://github.com/tehomio/lotan/issues/632)) ([d8e8c98](https://github.com/tehomio/lotan/commit/d8e8c981319907e05a36f3213d3f399bf7bf4c82))
* **hub:** apply lease reports that arrive during a tracker outage ([#629](https://github.com/tehomio/lotan/issues/629)) ([8e2b226](https://github.com/tehomio/lotan/commit/8e2b2269b16de2691291061d4183d3645a997d1e))
* **hub:** lease epic acceptance before beads and show queued runs ([#633](https://github.com/tehomio/lotan/issues/633)) ([38f6828](https://github.com/tehomio/lotan/commit/38f6828a7d7b98cb5ea1f7e2a362fa3d7c65d644))
* **skills:** make UX, deploy and docs-arch evals pass for a correct agent ([#611](https://github.com/tehomio/lotan/issues/611)) ([b7d839d](https://github.com/tehomio/lotan/commit/b7d839deca30772a0e1ae96b91f88e333872f086))

## [0.17.0](https://github.com/tehomio/lotan/compare/v0.16.1...v0.17.0) (2026-12-23)


### Features

* **lgw5:** [epic] Closed-Loop QA Breaker & Automated Escaped-Defect Remediation (closed-loop-qa-escaped-defects) ([#510](https://github.com/tehomio/lotan/issues/510)) ([d9c828d](https://github.com/tehomio/lotan/commit/d9c828d972a3c25b51f28033751b5777be8a9440))
* **te9ze:** Benchmark Scoring Validity, Runner Isolation & Golden Dataset Hardening ([#591](https://github.com/tehomio/lotan/issues/591)) ([14fc887](https://github.com/tehomio/lotan/commit/14fc88725c749a7eac612e6c6d86fea5c73302e9))


### Bug Fixes

* **itest:** fit Tier-1 integration suite in its 60s CI budget (lotan-0nbiy) ([#588](https://github.com/tehomio/lotan/issues/588)) ([c38addd](https://github.com/tehomio/lotan/commit/c38addd5117c3e0429dc5ad7a78ba298c95f80cc))

## [0.16.1](https://github.com/tehomio/lotan/compare/v0.16.0...v0.16.1) (2026-12-22)


### Bug Fixes

* **scheduler:** end an acceptance run when its agent reports done (lotan-m9m0c) ([#584](https://github.com/tehomio/lotan/issues/584)) ([6ceb949](https://github.com/tehomio/lotan/commit/6ceb9493b0c3fc24bfe28d1110cbd07f92c676ed))
* **spectrace:** ignore unarchived planning deltas in diff spec check ([#589](https://github.com/tehomio/lotan/issues/589)) ([842c9e3](https://github.com/tehomio/lotan/commit/842c9e35b108f9e586796ec4d4c96f3c5fe97488))

## [0.16.0](https://github.com/tehomio/lotan/compare/v0.15.1...v0.16.0) (2026-12-22)


### Features

* **64ns:** [epic] Epic Acceptance Gate, Per-Bead Scope Integrity & Bidirectional Spec-to-Test Traceability (epic-acceptance-and-scope-integrity) ([#477](https://github.com/tehomio/lotan/issues/477)) ([b35d3ac](https://github.com/tehomio/lotan/commit/b35d3acf75c4566d74e86b6a4abbe41a9ab5c579))

## [0.15.1](https://github.com/tehomio/lotan/compare/v0.15.0...v0.15.1) (2026-12-22)


### Bug Fixes

* **hub:** start CI on release PRs whose runs GitHub holds for approval (lotan-9oyl8) ([#568](https://github.com/tehomio/lotan/issues/568)) ([800b0b1](https://github.com/tehomio/lotan/commit/800b0b1574a8f66fd2f7ef1a0580159fcee4e2fe))

## [0.15.0](https://github.com/tehomio/lotan/compare/v0.14.9...v0.15.0) (2026-12-22)


### Features

* **envxj:** Server-side Release Please PR lifecycle & autonomous closeout (server-release-please-lifecycle) ([#557](https://github.com/tehomio/lotan/issues/557)) ([1883dd5](https://github.com/tehomio/lotan/commit/1883dd5e86e92c20b7849fe0a481e39826990e25))


### Bug Fixes

* **worktreesweep:** wait out a process caught exiting during the cwd scan (lotan-lv2ex) ([#566](https://github.com/tehomio/lotan/issues/566)) ([b17b683](https://github.com/tehomio/lotan/commit/b17b683294301bc4bb4fa3af941140edef973d8a))

## [0.14.9](https://github.com/tehomio/lotan/compare/v0.14.8...v0.14.9) (2026-12-22)


### Bug Fixes

* **1llza:** [epic] Thin-mode supervisor active LLM unblocker and LLM judge (supervisor-llm-unblocker-judge) ([#562](https://github.com/tehomio/lotan/issues/562)) ([e4bec17](https://github.com/tehomio/lotan/commit/e4bec1796101f8bc67b0eb839d2c9dd702e32936))
* **hub:** reconcile parked/obsolete runs and add governed bead unblock ([#552](https://github.com/tehomio/lotan/issues/552)) ([bde0624](https://github.com/tehomio/lotan/commit/bde062474464383fb6e111baa7b29b78983652cb))

## [0.14.8](https://github.com/tehomio/lotan/compare/v0.14.7...v0.14.8) (2026-12-22)


### Bug Fixes

* **9uvn:** [epic] Hub-Mode Post-Merge and Wedged Epic Drain Surfacing (hub-post-merge-wedged-surfacing) ([#497](https://github.com/tehomio/lotan/issues/497)) ([493837b](https://github.com/tehomio/lotan/commit/493837b4b9a495808ffcbfc46e7038902de70021))
* **dnvt:** agy fallback worktree resolution & user-scope agent parity (agy-fallback-worktree-resolution) ([#500](https://github.com/tehomio/lotan/issues/500)) ([f1d8a3b](https://github.com/tehomio/lotan/commit/f1d8a3b057c44260241084c2d042736cf5b5c96c))
* **hub:** auto-remove closed bead drains and hide done drains in UI ([#524](https://github.com/tehomio/lotan/issues/524)) ([41d8de5](https://github.com/tehomio/lotan/commit/41d8de5db4f1b7555e0f5c9add392f481d082a4e))
* **scheduler:** report parked lease outcome for hub-worker parks ([#544](https://github.com/tehomio/lotan/issues/544)) ([5f769df](https://github.com/tehomio/lotan/commit/5f769df03437ba6fd6aef68fbcb2ccba6c4be725))
* **skills:** file and drain fix beads on actionable closeout wakes ([#504](https://github.com/tehomio/lotan/issues/504)) ([6f6841a](https://github.com/tehomio/lotan/commit/6f6841ace437c4e6483132cdfa267d660f9cd93d))
* **skills:** wire prerequisite deps and park instead of escalating in supervisor unblock ([#541](https://github.com/tehomio/lotan/issues/541)) ([a4820cd](https://github.com/tehomio/lotan/commit/a4820cd61b8c84b956a3178e04be6710e9e899cb))
* **supervisor:** separate needs-decision from parked escalations ([#523](https://github.com/tehomio/lotan/issues/523)) ([9e345db](https://github.com/tehomio/lotan/commit/9e345db3346a5e70314471946b7003f5656efe28))
* **supervisor:** stop approval escalation spam and supersede stale ones ([#536](https://github.com/tehomio/lotan/issues/536)) ([35df5a1](https://github.com/tehomio/lotan/commit/35df5a194a6a5043319b005d82f9e94779541c62))

## [0.14.7](https://github.com/tehomio/lotan/compare/v0.14.6...v0.14.7) (2026-12-22)


### Bug Fixes

* **closeout:** check ChangeActive on matched PR head ref (lotan-zuee) ([#476](https://github.com/tehomio/lotan/issues/476)) ([63355c8](https://github.com/tehomio/lotan/commit/63355c827019c3e1162c4dbe39c2d8857ceffb50))
* **hubdispatch:** stop lease ack-timeout churn on busy workers ([#487](https://github.com/tehomio/lotan/issues/487)) ([755586a](https://github.com/tehomio/lotan/commit/755586aaabb65e906aa24cebbea5955faae6b2e3))
* **hubforge:** stop server flows exhausting GitHub App rate limit ([#492](https://github.com/tehomio/lotan/issues/492)) ([5cd40c7](https://github.com/tehomio/lotan/commit/5cd40c797fbbd28250dd170bf7e5425a61aa83c1))
* **renovate:** narrow secrets guardrail and merge approved Renovate PRs server-side ([#488](https://github.com/tehomio/lotan/issues/488)) ([69400bf](https://github.com/tehomio/lotan/commit/69400bf93689501b57d5c856b297f1ffe9a7ddff))
* **supervisorrun:** force recycle wedged agy turns and forbid schedule tool ([#485](https://github.com/tehomio/lotan/issues/485)) ([d244912](https://github.com/tehomio/lotan/commit/d24491272d81390ea1042d097b27af65b1d9cd9a))
* **tracker:** lotan binary/policy lookup, lease guard, assignee clear ([#468](https://github.com/tehomio/lotan/issues/468)) ([a1ea10e](https://github.com/tehomio/lotan/commit/a1ea10ede5ce1fb22fc058d5732b8b51c06488e6))

## [0.14.6](https://github.com/tehomio/lotan/compare/v0.14.5...v0.14.6) (2026-12-21)


### Bug Fixes

* **beads:** classify bd v1.3.4 plural not-found output as ErrNotFound ([#462](https://github.com/tehomio/lotan/issues/462)) ([ec6eacc](https://github.com/tehomio/lotan/commit/ec6eacc9d4e5194fdccac2ae5998f5bf496b3476))
* **hubcloseout:** use full clones for closeout mirrors ([#461](https://github.com/tehomio/lotan/issues/461)) ([32a40e6](https://github.com/tehomio/lotan/commit/32a40e6295d6d0711a2447ca3afdffb34455ee1a))
* **hubforge:** parallelize PR hydration to unblock release-train ([#459](https://github.com/tehomio/lotan/issues/459)) ([5c6b42a](https://github.com/tehomio/lotan/commit/5c6b42add6d58f7910e24fc857b1a8340b0c68ad))
* **hubserver:** serve index.html for dotted SPA routes ([#451](https://github.com/tehomio/lotan/issues/451)) ([686d56c](https://github.com/tehomio/lotan/commit/686d56cb9487893cf894383f118258e7dada3045))
* **hubui:** show shared hub drains on worker-mode drains tab ([#452](https://github.com/tehomio/lotan/issues/452)) ([b91ff0c](https://github.com/tehomio/lotan/commit/b91ff0c95fdc637a280038b1c793d1874fbf6c97))

## [0.14.5](https://github.com/tehomio/lotan/compare/v0.14.4...v0.14.5) (2026-12-21)


### Features

* **0ako:** Release-train capability gate, continuous branch sync, and per-repo dependency updates ([#409](https://github.com/tehomio/lotan/issues/409)) ([a0a801f](https://github.com/tehomio/lotan/commit/a0a801fe16e47fef7a12c731301728c052202b00))
* **3f9v:** Server-Hosted Supervisor Flows & LLM Alert Delegation (server-supervisor-alerts) ([#429](https://github.com/tehomio/lotan/issues/429)) ([e39b1e4](https://github.com/tehomio/lotan/commit/e39b1e45a4250a77b57a57183637c4814fc49b7d))
* **cv04:** [epic] Per-runner sandbox network isolation (pasta + bwrap) ([#425](https://github.com/tehomio/lotan/issues/425)) ([52b3bb9](https://github.com/tehomio/lotan/commit/52b3bb924263497b2702e191d55ac1441a6554b1))
* **cx9e:** [epic] Disk Space Management (disk-space-management) ([#446](https://github.com/tehomio/lotan/issues/446)) ([b84e8ff](https://github.com/tehomio/lotan/commit/b84e8ff894b302b06b12d4835e32d11502b1ccd9))
* **mhdg:** Supervisor Agy Harness Integration ([#424](https://github.com/tehomio/lotan/issues/424)) ([3ac5cff](https://github.com/tehomio/lotan/commit/3ac5cff0627f775d74e6a852db70044c3b481008))


### Bug Fixes

* **5k1e:** Two-Phase Post-Merge Epic Closeout, Blocked-Pane Release & Wedged-Epic Surfacing (epic-post-merge-deadlock) ([#442](https://github.com/tehomio/lotan/issues/442)) ([7f08afe](https://github.com/tehomio/lotan/commit/7f08afeaa91f9fbd1e4e3d5bdee1a40b1c667c36))
* **hub:** break hub-leased bead close/reap deadlock ([#419](https://github.com/tehomio/lotan/issues/419)) ([ecf2f7b](https://github.com/tehomio/lotan/commit/ecf2f7bd3255dc6a65cbe17c8b96e10f9643cb40))
* **hubcloseout:** open archive-only closeout PR for landed epics with an active OpenSpec change ([#371](https://github.com/tehomio/lotan/issues/371)) ([e51a8dd](https://github.com/tehomio/lotan/commit/e51a8dd7d56e307c45b6aafaa680841e860187bd))
* **hubserver:** avoid PR fan-out and bound latency on GET /release-train ([#368](https://github.com/tehomio/lotan/issues/368)) ([bad6d50](https://github.com/tehomio/lotan/commit/bad6d500b8c2e3ec9fea66362eafb4e0ef9cea82))
* **hubui:** retry transient GETs, refetch on SSE reconnect, add Retry ([#370](https://github.com/tehomio/lotan/issues/370)) ([18efacc](https://github.com/tehomio/lotan/commit/18efacc3f8eeac74ad49d83a975b5f5a213db1a0))
* **itaudit:** ignore unarchived openspec/changes deltas in spec-drift ([#447](https://github.com/tehomio/lotan/issues/447)) ([b28c6ae](https://github.com/tehomio/lotan/commit/b28c6ae5aa35739864ce0112f2cb25a98e93a283))
* **scheduler:** honor bd status=blocked and refuse ancestor --by ([#422](https://github.com/tehomio/lotan/issues/422)) ([135a831](https://github.com/tehomio/lotan/commit/135a83183955138d1349f3d626e62877a1106084))


### Miscellaneous Chores

* **deps:** update dependency typescript to v7 ([#402](https://github.com/tehomio/lotan/issues/402)) ([90529c2](https://github.com/tehomio/lotan/commit/90529c2f19d1e8c5a1f905561275b3b2df29be97))

## [0.14.4](https://github.com/tehomio/lotan/compare/v0.14.3...v0.14.4) (2026-12-20)


### Bug Fixes

* **server:** pure-Go forge access, distroless git image & PR closeout ([#366](https://github.com/tehomio/lotan/issues/366)) ([0f02e6a](https://github.com/tehomio/lotan/commit/0f02e6a1240e91a7234bc61edcf64786fa729757))

## [0.14.3](https://github.com/tehomio/lotan/compare/v0.14.2...v0.14.3) (2026-12-20)


### Bug Fixes

* **hubui:** show server version, enable stale-worker release train, harden drains ([#362](https://github.com/tehomio/lotan/issues/362)) ([8002afc](https://github.com/tehomio/lotan/commit/8002afc2a236f0ceb86397dda329a4b1a1f34bc6))

## [0.14.2](https://github.com/tehomio/lotan/compare/v0.14.1...v0.14.2) (2026-12-20)


### Bug Fixes

* **bench:** local Pi OAuth fallback, judge metadata & golden baseline ([#353](https://github.com/tehomio/lotan/issues/353)) ([45fa114](https://github.com/tehomio/lotan/commit/45fa114553751a0cc78691e2dcac3a4074852557))
* **hubui:** show live per-epic drains first on supervisor ([#360](https://github.com/tehomio/lotan/issues/360)) ([3adc89c](https://github.com/tehomio/lotan/commit/3adc89c2dbcb3724d90e5c9ff29d72b529af3dc3))
* **supervisor:** unblock-first question triage and escalation reasons ([#356](https://github.com/tehomio/lotan/issues/356)) ([3620512](https://github.com/tehomio/lotan/commit/3620512e5e2abf7d6448b3fa5025f0c3e8f38f37))

## [0.14.1](https://github.com/tehomio/lotan/compare/v0.14.0...v0.14.1) (2026-12-19)


### Bug Fixes

* **update:** publish split installs with gitignored .lotan/ and tracked adapters ([#348](https://github.com/tehomio/lotan/issues/348)) ([fe970d0](https://github.com/tehomio/lotan/commit/fe970d099a9ef4a4214b63e6fb55160dc3943611))

## [0.14.0](https://github.com/tehomio/lotan/compare/v0.13.3...v0.14.0) (2026-12-19)


### Features

* **fhux:** [epic] Server-Backed Supervisor Actions (0.14.0) ([#347](https://github.com/tehomio/lotan/issues/347)) ([32950b6](https://github.com/tehomio/lotan/commit/32950b6c07d7a3b58a33e8edd22419194cf95a2c))
* **openspec:** add loop-no-rebase-main-sync change ([#297](https://github.com/tehomio/lotan/issues/297)) ([2f19477](https://github.com/tehomio/lotan/commit/2f19477aebfa001b5814d7d303b5cccdc2895622))
* **proto:** add ResetBranch, LeaseVaultToken, and SupervisorWake to hub.proto ([#295](https://github.com/tehomio/lotan/issues/295)) ([ef3e6f9](https://github.com/tehomio/lotan/commit/ef3e6f991dd66cf19bd4b6a2a65d4de124c27bf0))
* **t51w:** [epic] Behavioral Skill Test Suite (skill-test-suite) ([#294](https://github.com/tehomio/lotan/issues/294)) ([e59284b](https://github.com/tehomio/lotan/commit/e59284b62ef039684228d0097fb220caf1621925))
* **t753:** [epic] Video generation persona, modular skill suite, and Lotan overview video (video-generation-skills) ([#280](https://github.com/tehomio/lotan/issues/280)) ([ab0517e](https://github.com/tehomio/lotan/commit/ab0517e34c9419dc88c6645f0ff823f7bbcd2131))
* **w1gg:** Multi-surface UX designer persona, skill suite, and Hub Web UI revamp (ux-suite-webui-revamp) ([#328](https://github.com/tehomio/lotan/issues/328)) ([63f0de4](https://github.com/tehomio/lotan/commit/63f0de487102b48fda4b0bb26499f56a84a2e5f8))
* **w8us:** Scheduler integration test suite, spec-drift audit & anti-bloat governance (0.14.0) ([#337](https://github.com/tehomio/lotan/issues/337)) ([3a8592f](https://github.com/tehomio/lotan/commit/3a8592f6981d1fc9a69db9221abf27fea7447efc))
* **wbov:** No-rebase loop, targeted skill sync, and safe local main sync ([#341](https://github.com/tehomio/lotan/issues/341)) ([1bf4198](https://github.com/tehomio/lotan/commit/1bf41985c7c2947fdba4d584c2dc61f90b414aca))


### Bug Fixes

* **supervisor:** forward caller operator environment securely into launched supervisor pane ([#321](https://github.com/tehomio/lotan/issues/321)) ([a9eafd4](https://github.com/tehomio/lotan/commit/a9eafd42370538245c25e341405554034d74c280))
* **supervisor:** ignore active-worker and out-of-drain beads in deploy-bead-unclosed ([#342](https://github.com/tehomio/lotan/issues/342)) ([17b9403](https://github.com/tehomio/lotan/commit/17b9403679ebf2bdd1fa6f29d94b1e3f6384efb6))
* **supervisor:** triage worker questions with supervisor LLM first ([#320](https://github.com/tehomio/lotan/issues/320)) ([6050f0f](https://github.com/tehomio/lotan/commit/6050f0f575be6d03566d7604600312422ce1e073))

## [0.13.3](https://github.com/tehomio/lotan/compare/v0.13.2...v0.13.3) (2026-12-19)


### Bug Fixes

* **hubui:** move Status snapshot card below Context on Supervisor screen ([#281](https://github.com/tehomio/lotan/issues/281)) ([89ef320](https://github.com/tehomio/lotan/commit/89ef320cf3011fd3dcdf48f07c5d26dc48e39c38))
* **hubui:** surface supervisor escalations and operator decisions on the Supervisor screen ([#289](https://github.com/tehomio/lotan/issues/289)) ([c7170aa](https://github.com/tehomio/lotan/commit/c7170aa8a8b2f71a236f7e3d8c54aecd57fcc92f))
* **supervisor:** enrich deploy approval cards and avoid double-prompting approved deploys ([#286](https://github.com/tehomio/lotan/issues/286)) ([8aaef10](https://github.com/tehomio/lotan/commit/8aaef10d64af2e4b527ad9c64c35c9ee61dd577e))
* **telemetry:** stamp lotan.drain.epic into worker OTEL_RESOURCE_ATTRIBUTES ([#283](https://github.com/tehomio/lotan/issues/283)) ([f56de98](https://github.com/tehomio/lotan/commit/f56de98a3c91c6d5d40eb1345a5f63571a1ea0ce))

## [0.13.2](https://github.com/tehomio/lotan/compare/v0.13.1...v0.13.2) (2026-12-18)


### Bug Fixes

* **hubui:** show active worker questions on the Supervisor screen ([#278](https://github.com/tehomio/lotan/issues/278)) ([7213c65](https://github.com/tehomio/lotan/commit/7213c65caf8eba44eee83bee86a3d6698b658014))
* **supervisor:** scope deploy approvals, prune cards, dedup wakes ([#276](https://github.com/tehomio/lotan/issues/276)) ([0b94b46](https://github.com/tehomio/lotan/commit/0b94b4663c326b7c717871cad5cd4700317a4db3))

## [0.13.1](https://github.com/tehomio/lotan/compare/v0.13.0...v0.13.1) (2026-12-18)


### Features

* **evalcore:** use the local Pi login for eval runs without --key-env ([#269](https://github.com/tehomio/lotan/issues/269)) ([b4f5031](https://github.com/tehomio/lotan/commit/b4f5031bef545d8befd61a7237010a9a0196e1ee))


### Bug Fixes

* **supervisor:** prompt panes, opus default, error logs, blocked culls ([7130fb2](https://github.com/tehomio/lotan/commit/7130fb218ca42b4ab511d61aee5549134f28cb9d))
* **supervisor:** use hub admin token under strict auth ([#272](https://github.com/tehomio/lotan/issues/272)) ([b496b49](https://github.com/tehomio/lotan/commit/b496b491a66def13857a88a1eecc02a937d7d603))

## [0.13.0](https://github.com/tehomio/lotan/compare/v0.12.0...v0.13.0) (2026-12-18)


### Features

* **awct:** Architecture documenter persona, docs-arch skill family, and Miro sync ([#242](https://github.com/tehomio/lotan/issues/242)) ([5bde539](https://github.com/tehomio/lotan/commit/5bde53988b06be4a33f790f4535449a38439e639))

## [0.12.0](https://github.com/tehomio/lotan/compare/v0.11.1...v0.12.0) (2026-12-18)


### Features

* **9fmf:** [epic] Complete supervisor runtime & plugin production backings (supervisor-complete-backings) ([#266](https://github.com/tehomio/lotan/issues/266)) ([3698ca8](https://github.com/tehomio/lotan/commit/3698ca8d48e672e3b3edaf9b73b2c7b36c23e59b))
* **herdrcore:** attach herdr.space workspace to workers and supervisors ([#239](https://github.com/tehomio/lotan/issues/239)) ([e8d6495](https://github.com/tehomio/lotan/commit/e8d64951995ea4b36f75f1c2470abfc29ff0d4fd))
* **video:** add video-producer persona, skill suite, and overview video ([#259](https://github.com/tehomio/lotan/issues/259)) ([be58b95](https://github.com/tehomio/lotan/commit/be58b95f9b406295c1f33b58d34a43200b6de2ba))


### Bug Fixes

* **supervisorforge:** compute PR checks without statusCheckRollup ([#251](https://github.com/tehomio/lotan/issues/251)) ([84bac15](https://github.com/tehomio/lotan/commit/84bac15e8f62613ca674ecf72c0564505d7df023))

## [0.11.1](https://github.com/tehomio/lotan/compare/v0.11.0...v0.11.1) (2026-12-18)


### Bug Fixes

* **release:** verify darwin main.version stamp via Mach-O symbol table ([#232](https://github.com/tehomio/lotan/issues/232)) ([d87d65a](https://github.com/tehomio/lotan/commit/d87d65a8a906f5fbe657ddf273b8b21d3b94cf31))

## [0.11.0](https://github.com/tehomio/lotan/compare/v0.10.0...v0.11.0) (2026-12-17)


### Features

* **831o:** Automatic agy fallback for google-ai-ultra monthly quota exhaustion ([#210](https://github.com/tehomio/lotan/issues/210)) ([a768b38](https://github.com/tehomio/lotan/commit/a768b38279bc18bb97653c9421d22b8cad662e62))
* **agy:** automatic provider fallback for google-ai-ultra monthly quota exhaustion ([#188](https://github.com/tehomio/lotan/issues/188)) ([4ebb50a](https://github.com/tehomio/lotan/commit/4ebb50ac542658d1b3d34a0f77cd9964593b262a))
* **e0jw:** Unified supervisor plugin system (supervisor-plugins) ([#171](https://github.com/tehomio/lotan/issues/171)) ([a1361bf](https://github.com/tehomio/lotan/commit/a1361bf2e5221059b68067a26cb70fef31ccb364))
* **hk8y:** Managed drain and supervisor lifecycle ([#194](https://github.com/tehomio/lotan/issues/194)) ([083babb](https://github.com/tehomio/lotan/commit/083babb42515deb74fa193bad9339cc25db6e747))
* **hss0:** Managed supervisor runtime (supervisor-runtime) ([#195](https://github.com/tehomio/lotan/issues/195)) ([df0b9cf](https://github.com/tehomio/lotan/commit/df0b9cfcefd775532a20d678ab143256cbc5bd42))
* **jyi3:** Deterministic supervisor flows (deterministic-supervisor-flows) ([#219](https://github.com/tehomio/lotan/issues/219)) ([9dfbe38](https://github.com/tehomio/lotan/commit/9dfbe38a803e7324399ed61268dacf067940b3db))
* **q1ss:** Supervisor Alerts OIDC Authentication (supervisor-alerts-oidc-auth) ([#213](https://github.com/tehomio/lotan/issues/213)) ([612550c](https://github.com/tehomio/lotan/commit/612550c7f6aa177a5ce3323713d367eab02068ed))
* **tx9z:** hub-bead-dispatch: centralized hub bead dispatch & worker mode ([#231](https://github.com/tehomio/lotan/issues/231)) ([d8ff134](https://github.com/tehomio/lotan/commit/d8ff1344df6cc3f713fa516a54aee756bf78063e))


### Bug Fixes

* **scheduler:** hold a provider whose pane froze on its own HTTP 429 ([#189](https://github.com/tehomio/lotan/issues/189)) ([62f0720](https://github.com/tehomio/lotan/commit/62f0720e1dd039d29330cee0f263dd15cd5e1498))

## [0.10.0](https://github.com/tehomio/lotan/compare/v0.9.0...v0.10.0) (2026-12-16)


### Features

* **25eq:** Auto-drain accepted Research epics ([#147](https://github.com/tehomio/lotan/issues/147)) ([072a6ce](https://github.com/tehomio/lotan/commit/072a6ceb461a41bce49e688031c8416449d76ec0))
* **3ewp:** Supervisor Renovate watch & research epic auto-close (supervisor-renovate-epics) ([#156](https://github.com/tehomio/lotan/issues/156)) ([68899c7](https://github.com/tehomio/lotan/commit/68899c7e4153e468e6fba112a944de17529bf389))
* **d0b6:** Supervisor alert watch & skill-refresh notifications ([#149](https://github.com/tehomio/lotan/issues/149)) ([36afde6](https://github.com/tehomio/lotan/commit/36afde65fd602ba49feabee3d840836a3184db67))

## [0.9.0](https://github.com/tehomio/lotan/compare/v0.8.0...v0.9.0) (2026-12-16)


### ⚠ BREAKING CHANGES

* Phase 3 Lotan contraction & v0.9.0 release prep (lotan-8vc.1.12-17)

### Code Refactoring

* Phase 3 Lotan contraction & v0.9.0 release prep (lotan-8vc.1.12-17) ([fff6c5f](https://github.com/tehomio/lotan/commit/fff6c5fa8cf7e3f44e6e69797bffce107a2a72fa))

## [0.8.0](https://github.com/tehomio/lotan/compare/v0.7.1...v0.8.0) (2026-12-15)


### ⚠ BREAKING CHANGES

* Phase 1B canonical lotan asset suite & v0.8.0 release prep (lotan-8vc.1.7-8)

### Code Refactoring

* Phase 1B canonical lotan asset suite & v0.8.0 release prep (lotan-8vc.1.7-8) ([bbc53be](https://github.com/tehomio/lotan/commit/bbc53bed7de6e3c282c749f83aca7b4757353487))

## [0.7.1](https://github.com/tehomio/lotan/compare/shachar/0.7.0...shachar/0.7.1) (2026-12-15)


### Features

* **bridge:** Phase 1A dual-compat bridge release (lotan-8vc.1.1-6) ([ad60456](https://github.com/tehomio/lotan/commit/ad60456229b558af8de80d3554449b0f5ac86c26))
* **ffta-2:** E2: Harden OS sandbox confinement & close host-credential / git-hook escapes ([#115](https://github.com/tehomio/lotan/issues/115)) ([30d5471](https://github.com/tehomio/lotan/commit/30d54719e2d30ce71a020eecf4873ce8567c6b44))


### Bug Fixes

* **ffta-1:** E1: Close untrusted-repo config & lifecycle RCE trust-boundary gaps ([#113](https://github.com/tehomio/lotan/issues/113)) ([8dce820](https://github.com/tehomio/lotan/commit/8dce82029ccef952aaf19ce17bbcd63616992542))

## [0.7.0](https://github.com/tehomio/lotan/compare/shachar/0.6.0...shachar/0.7.0) (2026-12-12)


### Features

* **scheduler:** Pi settings auto-activation, drift verification, and unroutable provider handling ([#93](https://github.com/tehomio/lotan/issues/93)) ([4687f0d](https://github.com/tehomio/lotan/commit/4687f0d959fb87ce0a0672d6ee64a511dcafe281))

## [0.6.0](https://github.com/tehomio/lotan/compare/shachar/0.5.0...shachar/0.6.0) (2026-12-11)


### Features

* **66x4:** Multi-provider model flipping with native Pi google-ai-ultra ([#86](https://github.com/tehomio/lotan/issues/86)) ([68a65c9](https://github.com/tehomio/lotan/commit/68a65c978cb4e9f759d6f65e32e8ad83d29e90d8))
* **research:** multi-provider model flipping with native Pi google-ai-ultra ([#77](https://github.com/tehomio/lotan/issues/77)) ([0ae69fa](https://github.com/tehomio/lotan/commit/0ae69fac79a507e41470a029253c45a9a7c6adbf))

## [0.5.0](https://github.com/tehomio/lotan/compare/shachar/0.4.0...shachar/0.5.0) (2026-12-11)


### Features

* **7j8:** epic-close-on-pr-merge: Epic closeout on PR merge and release confirmation ([#65](https://github.com/tehomio/lotan/issues/65)) ([1f983eb](https://github.com/tehomio/lotan/commit/1f983eb684de394ac00171561b08660450eee576))
* **sv0:** enterprise-work-support: Enterprise SWE support (hardening, stealth mode, multi-harness, lifecycle hooks, Forge review loop, spend caps) ([#76](https://github.com/tehomio/lotan/issues/76)) ([a88bd7f](https://github.com/tehomio/lotan/commit/a88bd7f3dba57d0d99494700a6515f53f1f33ed4))

## [0.4.0](https://github.com/tehomio/lotan/compare/shachar/0.3.0...shachar/0.4.0) (2026-12-10)


### Features

* **config:** allow home-local [tracker] identity when none committed (lotan-6c4) ([#34](https://github.com/tehomio/lotan/issues/34)) ([0846ef2](https://github.com/tehomio/lotan/commit/0846ef25d1c570f7dbba268bf3ff5a47138ef51b))
* **ziz:** agentic-benchmark-suite: Native agentic benchmarking suite (shachar bench) ([#45](https://github.com/tehomio/lotan/issues/45)) ([6bde748](https://github.com/tehomio/lotan/commit/6bde7484af180c61f1d034f4a0400b685bed6cd1))


### Bug Fixes

* **deps:** resolve Snyk HIGH open-source findings (lotan-9ya) ([#31](https://github.com/tehomio/lotan/issues/31)) ([5ce1cf6](https://github.com/tehomio/lotan/commit/5ce1cf65d3c77d1a2b481fc9d6f548d2fec6d0a9))

## [0.3.0](https://github.com/tehomio/lotan/compare/shachar/0.2.2...shachar/0.3.0) (2026-12-10)


### Features

* **<slug>:** &lt;title&gt; integration PR opened via github.Client until merged. ([0984a7b](https://github.com/tehomio/lotan/commit/0984a7b247fcc1bc01743435900601a2979c76f2))
* **context:** add contextlint and contextaudit with budget roll-up ([#10](https://github.com/tehomio/lotan/issues/10)) ([0899e64](https://github.com/tehomio/lotan/commit/0899e641be1a3f6be0ee44cecf24cbd204ddff3a))
* **context:** add contexttest and contexteval packages ([#16](https://github.com/tehomio/lotan/issues/16)) ([e80eaed](https://github.com/tehomio/lotan/commit/e80eaedf902945132db412a7aaaf178562379355))
* **contextstd:** add context standards manifest, overlay loader and instruction-budget parser ([#7](https://github.com/tehomio/lotan/issues/7)) ([4805c4d](https://github.com/tehomio/lotan/commit/4805c4dde765a287fed34fdad4e72f909f10272b))
* **context:** wire shachar context and standards CLI subcommands ([#20](https://github.com/tehomio/lotan/issues/20)) ([9a780f5](https://github.com/tehomio/lotan/commit/9a780f5042ae74372233986eb994ff4c33675977))
* **researchstd:** add compiled research registry and integrity checker ([#5](https://github.com/tehomio/lotan/issues/5)) ([38a4628](https://github.com/tehomio/lotan/commit/38a4628daba94e20b8c99634731126a9cf1e4002))
* **scheduler:** wire epic integration branches and epic-close PR lifecycle ([#18](https://github.com/tehomio/lotan/issues/18)) ([0984a7b](https://github.com/tehomio/lotan/commit/0984a7b247fcc1bc01743435900601a2979c76f2))
* **skills:** author context-* and frontier-research-update skills ([#23](https://github.com/tehomio/lotan/issues/23)) ([b0ce5b6](https://github.com/tehomio/lotan/commit/b0ce5b651110d8fb7618e3dcc575ce4166ce9b5e))
* **worktrees:** add epic integration branch primitives ([#14](https://github.com/tehomio/lotan/issues/14)) ([4f03b77](https://github.com/tehomio/lotan/commit/4f03b77c7de046016ec8d77568092077cf4634e7))


### Bug Fixes

* **fleets:** default tab_base to repo name and adopt explicit home tab ([#15](https://github.com/tehomio/lotan/issues/15)) ([7f5341f](https://github.com/tehomio/lotan/commit/7f5341f52daae50402bc6fbd94c7484013d7a0b9))
