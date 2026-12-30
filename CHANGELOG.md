## AXO · 本次更新

- **保活**：任务行左侧显示分类，中间显示任务标题，右侧标注难度。失败保留状态和详情，不再单独占一行；渠道健康条可显示最近 24 小时的保活结果。
- **请求日志**：默认仅显示外部调用，按数字 ID 从新到旧排列。处理中请求不再置顶，刷新或完成后仍按 ID 排列。
- **评测台**：作品卡上的请求、回复和工具调用固定为三列。原生客户端写完完整 HTML 后，即使后续自检失败，退出客户端仍可预览已有作品，不计为测试成功。

- **模型价格**：下拉切换模型，保留卡片已有的价格、零价和分时设置，不再弹窗要求清空。空卡仍可自动查价。
- **专项测试与保活**：拉开运行状态和任务名的间距，窄屏自动换行。
- **凭据提醒**：区分 Codex 登录失效、额度暂不可查与数据过期。刷新成功后清除提示。
- **故障转移**：换渠道前参考并发请求刚返回的结果，不改变重试上限和原有偏好。
- **渠道健康条**：没有调用的时段保留浅灰格。有调用时，悬停可看调用次数、成功率、首字延迟和吞吐率；单次检查只显示结果和耗时。跨时段的调用仍按结束时间计入，分组仍展示每条请求的最近结果。

## 其他变更记录
- Channels now count active Bench and keepalive calls without reserving regular traffic slots.
- Parallel Codex title requests still appear in the request log but no longer count as task replies or trigger premature archiving of Bench results.
- Bench shows open client windows separately so a finished task no longer looks like it is still running.
- Scheduled Bench clients can save HTML in their own workspace without an interactive approval. Rotation waits for a busy target instead of skipping its turn.

- Channel names, models and clients now line up in keepalive and bench lists. Keepalive groups default to client-based names rather than a channel and a stale target count. Keepalive now opens directly to groups and channel rows without the single-channel launch bar. Quick launch remains available in Bench.

- Keepalive’s 365 tasks now use independent scenarios. Filter by difficulty, then browse by category or search by number. Levels use message count until three completed runs have measured tool calls. Paper lists remain available without a manual upload button. Existing custom task banks, papers and rotation progress are preserved. Temporary tool files in the run workspace are removed on exit.
- Bench and keepalive show task messages, complete replies and tool calls in aligned columns. Tool continuations and retries are no longer counted as new prompts. Normal HTTP status codes are hidden.

- Channel bench opens Claude Code or Codex CLI in its own local Windows terminal with the desktop test question. The selected channel and model stay fixed for that window. Existing works remain available in history.

- Channel price matching recognizes versioned model names such as DeepSeek V4.1 Flash when the developer lists a rolling model ID. Saved prices still use the channel's model ID.
- Monitor tasks now share questions within one instance. Each target keeps its own rotation and history.

- Removed the proxy preset `restricted` health status and its conflict/scope suppression rules: proxy endpoints report available or unavailable directly, and explicit proxy presets take precedence over per-channel auth or scheme differences on the same host:port.
- Channel model price multiplier and model cost inputs now accept arbitrary decimal precision (such as `0.117`) without failing browser form validation.
- Failover on 100+ turn signed OMP histories now avoids non-sticky turn-capped channels when healthy uncapped routes for the same model are available, and defers capped routes behind uncapped peers during failover while keeping active sticky sessions on capped channels and real turn-limit refusals unchanged.
- The maximum cross-channel retry setting now allows 0-20 channel switches; the backend clamps out-of-range values too. Same-channel retry limits remain unchanged.

- Egress and Prompt Protection now have distinct icons. The client settings tab refreshes saved values, and channel changes are reflected in Egress.
- A monitor can be paused even after a target is removed, without changing its questions, history or rotation. Starting it still requires configured targets.
- Request details refresh attempts and usage when a request ends, including cancellations. A failed internal stream no longer marks the whole request failed during failover. Completed tool calls retain repaired arguments.
- Groups show the latest attempt beside each request's outcome and keep participation changes scoped to the mapped group. A cooling channel no longer blocks an available fallback at capacity admission. After full recovery, a new failure waits behind earlier failures of equal severity.

- Edit API keys to add, change or clear user notes and choose or customize the active profile, including on service accounts. Only system owners can change ordinary key notes. Historical usage groups by the current note. Managed recipients stay bound.

- The requests table shows mapped model aliases together with the request's actual executed model directly in the Model column (`requested → executed`) without adding a separate column, updating live across retries and keeping the full attempt history in the hover tooltip.

- After a full outage, each retry sweep can reach the last eligible channel again. Recovery and later failures now respect their order, so a healthy channel can rejoin its peers without an old failure pushing it back. Stream completion retains the provider's final response and usage when followed by a transport end marker.

- Pre-output failover now treats every authorized channel independently and switches on any upstream failure (including 400/401/402/403/404/422/429/5xx, policy/parameter errors, empty responses, and transport errors) without stopping on status-code, keyword, same-site, or `recovery-scope` tag gates. Upstream failures also demote the failing channel in failover order. Delivered output, client cancellation/timeouts, local authorization denials, local request/history/100-turn guards, and single probes keep their existing stop boundaries.
- Failover routes restore session stickiness as soon as remaining failure penalty reaches zero, and equal-weight recovered channels rejoin the healthy primary band once back at their native rank. The requests table styles retried rows by final request outcome (green when completed, red only when failed) while keeping per-execution badges in the retry tooltip.

- Retention now runs on replicas without enabling external probes or syncs. Cleanup and its preview use the full retention period regardless of host time zone. Disabled categories are skipped by default in manual cleanup. SQLite databases configured for incremental reclamation return unused space after cleanup.

- Failover now yields a few places on an isolated failure and moves farther back on repeated failures. Retrying the same route within a request does not multiply the penalty. Confirmed answers on the same channel and upstream model also help other groups recover gradually. Configured weights and retry limits are unchanged.

- Channel bench now uses the full candy and animated artwork challenge. Completed, failed and stopped runs can be deleted from history, the result panel, gallery cards and previews. Confirmation warns when the saved work will be deleted. Running tests and request logs are preserved.

- Channel bench keeps confirmed HTML saves available for preview when a later turn fails, including in existing histories. Failed tests keep their status and errors. Same-name channels show their default models in the picker.

- The profile directory separates locally installed bench clients from saved templates. It retains current versions, defaults and profiles referenced by enabled or disabled channels. A 403 explicitly requiring the latest Claude Code is reported as a client restriction, not a successful test.

- Basic channel tests now use a longer AxonHub greeting and ask for a one-sentence introduction. Responses WebSocket tests also use the configured prompt. Custom prompts, monitor question banks and Channel bench are unchanged.
- Basic tests report RelayFor's unbilled short-request refusal as a failure. Channel bench distinguishes a per-turn timeout from a disconnected worker or an upstream HTTP error.
- Windows Channel bench can start Claude Code without elevated permissions when Windows denies changes to a newly created workspace's integrity label.
- Channel bench shows when Claude Code is thinking and reports an exhausted output limit instead of an empty HTTP 400. It does not replay the prompt with a larger budget.

- All local AXO panels share Channel bench (专项测试). On a host with an isolated CLI runner, choose one channel to run Claude Code or Codex CLI, follow live output, stop the test and preview its HTML. Opening the page does not run a test. Hosts without a runner can still show their own history.

- Requests end as soon as no further retry is possible. Intercepted upstream errors stay out of the conversation. The request list shows a wait only when another attempt is scheduled.

- Before asking OMP to compact after 100 replies, failover prefers an eligible, healthy route for the same model that can keep the history. Signed Messages histories only get this preference for their own previous successful channel. Real turn-limit refusals still stop failover.
- OpenAI channel overrides can report `ultra` as the sent effort, including fixed settings for a specific upstream model. This is not confirmation of the provider's internal effort.
- Model mapping aliases use the same picker as target models and still support manual entry. A Claude Code-only rejection now marks the channel test as not applicable rather than suggesting that the model is unavailable.

- Failover can recover from upstream connection timeouts and skip routes withdrawn while queued. A provider's Retry-After no longer holds back independent, available routes. Chat streams wait for deliverable content before committing. Empty-response detection also checks the final result of internally streamed requests.

- The proxy presets page now also lists attempts per channel and per exit IP: successes, failures, status codes, average latency and first-token latency, with the country flag and city. The exit IP is the one the health probe last measured for that channel's proxy, recorded at dispatch; no extra probe or request is issued, and attempts without a measured IP are not counted.
- Proxy traffic and exit-IP tables show channel names only and hide deleted-channel rows. Deleted channels' historical bytes remain in monthly totals.

- Failover respects the configured channel-switch limit in each round, even when more providers are available. Same-channel retries count separately. With recovery enabled, the next round prioritizes eligible channels not yet tried.

- Failover recognises explicit exhausted user balances. A single-key channel's failure lowers its priority across aliases of the same model; a request started before that failure cannot clear it.

- Proxy Presets is now a sidebar page. Owners can view monthly upload and download by channel, including prior months. Changing a node keeps the channel's total. Months start at midnight UTC+8; reported payload sizes exclude protocol overhead.

- Model pricing refreshes all providers from the Models.dev catalog, without contacting individual vendors. Channel matching can use the saved catalog while the model library loads. Existing channel prices and past costs are unchanged.
- Matching a context-priced model selects all rates by total input, including cached tokens. Existing volume tiers still use each item's own count. Rejected quotes no longer fall back to old catalog prices.

- Each channel monitor task can keep an ordered list of questions and expected answers. Answer checks rotate independently for each target; plain response checks leave the question order alone.
- A channel's status switch enables or disables it without a confirmation dialog or automatic model test. The switch updates only after the server confirms the change. Bulk actions, archiving, restoring and deleting still require confirmation.
- On Linux, operators can select individual ordinary Responses API channels for standard HTTPS through their assigned proxy. Unselected Codex channels still require a supported Windows backend. Selecting a transport does not enable a channel or grant provider access.
- Channel and credential tests now make one upstream attempt per selected credential. HTML, incomplete streams and empty replies still fail the test; regular API requests keep their configured retry budget.
- Gemini in Messages format retains the original tool-call and result IDs when replaying a provider-signed assistant turn. Unsigned and non-Gemini conversations keep their existing behavior.
- A channel can opt into native Responses turn recovery. When the provider explicitly permits compaction before any model output, a supported HTTP route can spend two remaining same-channel attempts on one official compact and one continuation. Their reported usage is priced per operation under one logical request. No alternate identity or local role rewriting is used.
- The channels page updates call and queue counts without flashing a refresh notice on every poll. Expired or failed samples are still marked, and the health row stays in place when a call starts or ends.
- Quick Add displays only the suggested model choices and Add action, and takes no space when there are none. Online Fetch is separate and appears only where usable. Fixed-exit channels retain manual and quick entry without disabled discovery controls or explanatory banners.
- The channel form aligns Native Request Compatibility, Supported Models and Quick Add with the other fields. Added models wrap within the controls column without moving the input or buttons.
- Channel owners can select a saved exit from this instance for a new fixed route. In the editor, changing an existing plain-client channel's exclusive account exit requires a separate confirmation. Shared accounts remain read-only, and a stale confirmation cannot overwrite a newer choice.
- Fixed-exit channels do not send model discovery or sync requests through the default connection. The channel form keeps manual entry and local model selection available. A refused sync preserves the saved models and sync preference.
- The routing groups page keeps configured channels visible in base weight order when the live preview is delayed or temporarily unavailable. A missing recent-health sample is not a routing failure; live rankings and actual request history remain distinct.
- The project request history loads and refreshes without reading large request bodies to sort the entire project. Refreshes share the read already in progress, leaving the page cancels it, and a failed read is distinguished from an empty history. Ordering, cursors, counts and project permissions are unchanged.
- Hid the standalone site-account panel while retaining account data, proxy/identity handling and key bindings. Channel cards show one primary protocol, right-aligned wrapped behavior badges, no User-Agent copy icon, and no redundant channel-proxy label under the effective exit.
- Proxy preset rows open the name/address editor directly from the right-hand Edit action, without an intermediate details expander. Existing endpoint, permission and node-switching safeguards are retained.
- API key management groups the recipient/channel-access entry with the create-key actions in the top-right toolbar. Ordinary keys and recipient-restricted keys are distinguished without changing existing grants or issuing replacement keys.
- Key labels distinguish the creator from the optional user note in plain language; an empty note no longer implies shared use. The key page identifies a system owner as having the highest management access. Key names are described as notes, not model restrictions.
- Channel price editors wait for fresh prices before opening, keep drafts separate by project and channel, and reject saves based on a changed price group. Empty rates remain unfilled; an intentional zero stays free. Cross-provider matching uses exact model IDs rather than the channel's wire format.
- Quick Add shows a short flagship/recent list without removing manual models or the full catalog; Bailian and Doubao resolve their actual catalog providers. Model and developer association dialogs retain the authenticated session when loading their settings.
- Provider refusals remain visible across Responses, Chat, Messages and Gemini conversions. Gemini tool-fragment compatibility withholds an incomplete call's signature until the call can be delivered; the Messages alias restores the client's declared tool names as the primary endpoint does.
- Probe-not-applicable outcomes remain neutral in channel health and single/batch key results. Proxy health no longer attributes one configuration's success to a conflicting configuration at the same address, and User-Agent summaries distinguish deletion from explicit suppression.
- Fastest-model and fastest-channel rankings exclude samples without measurable output time consistently from tokens, duration and sample counts. Reference estimates retain exact context-price bands and reject incomplete or ambiguous quotes rather than inventing a rate.
- Empty attempts keep only explicitly reported upstream token counters in their own failure diagnostics; they do not become successful usage or client charges. Unread usage after an empty terminal is not inferred or fetched for accounting.
- Single-dispatch routes and local authorization refusals stay terminal. An ordinary provider's billing failure does not stop other eligible channels from answering.
- Authenticated API routes remove local credentials from forwarded query strings. Privacy-scoped managed-key detail and quota lookups use the same digest identity as authentication; ordinary key issuance rejects reserved managed prefixes without changing existing keys.
- Total-failure waiting now bounds the entire pre-output phase, including request-body reads and queued Responses WebSocket turns. Attempts share one deadline; accepted streaming output releases that timer without disabling client cancellation or truncating a long response. Wait entries are isolated per logical turn.

### Added

- Claude Code body compatibility is an opt-in channel gate: it adds the CLI identity preamble, preserves the original system and real tools, and adapts an internally streamed response back to non-stream callers. It does not add dummy tools or force the 1M beta; Basic mode is unchanged.
- Pre-output error interception (A) and the total-failure wait (B) apply to every authenticated API-key client on the Chat, Responses and Messages entrypoints, not only OMP-profile keys. Responses WebSocket generation turns enter the same configured policy. Monitor probes and panel tests still make one attempt and show the real error; Gemini Native is not covered.
- Anthropic channels have an "Adaptive thinking" switch under reasoning effort; it replaces outbound `thinking` with `{"type":"adaptive"}`, which Claude Opus 4.7+ requires.
- Row, key and monitor tests allow 2048 output tokens so channels that force a high thinking level can still answer; an empty answer cut off by the limit is reported as such.
- The channel Health column places the latest monitor sample at its probe time and hides it once it is older than the visible buckets.
- A tab left open across a release reloads itself once when a lazy chunk from the old build is gone.

- The channel Health column shows active calls even without a concurrency limit, independently of historical probe bars. A round control beside the Admin heading opens the sidebar editor; both groups preview before saving, even when all links are hidden.
- Proxy presets and channel exits show saved names, measured IPs, local country flags and location tooltips. One automatic-check switch replaces per-row checks, retaining each instance's 15/30/60-minute schedule. Opening the page never probes; fixed or restricted exits are skipped, and missing location details or quality scores are not invented.
- Owners can open Monitor on all three builds. Each instance keeps its own targets and history; new tasks start off and a paused replica requires explicit local scheduling opt-in.
- On the private Linux server, an owner can issue one-time model keys to a named recipient with a per-person channel allowlist. Candidate selection, retries, saved references and model discovery enforce the grant; an ordinary key's display label is not an access grant.
- Request logs have an optional User-Agent column. It is off by default and shows only the saved inbound header, not a channel setting. Long values can be viewed or copied in full.
- The channel list supports a secondary name or creation-time order from View. Header sorting remains primary; cursor pagination orders ties across the whole result. This does not change routing weights.

- Added an opt-in per-channel Gemini tool-fragment compatibility switch for native Gemini contents endpoints. It defaults off, is independent of OMP/identity/proxy settings, and remains saved when another protocol is selected. Its UI state is configuration, not proof of upstream connectivity.
- Request log sources can be combined in the server-side filter: external API calls, monitoring, and tests (including Playground). New monitor probes are recorded separately in requests and usage; historical records keep their original source.
- System owners can assign an immutable recipient label when issuing a project or service API key. Requests distinguish the recipient from the key creator; project usage groups ordinary API calls (including failures), tokens and costs by recipient across keys. Unassigned/shared keys stay unattributed. Labels do not grant access, create logins, or alter routing.
- **System Settings → Proxy Presets** manages this instance's saved endpoints and shows matching listener and node status in the same row. Owners can switch nodes on verified, controllable ports; saving or changing a preset does not open a listener or reconfigure a channel. The former Egress ports link redirects here.
- Added per-channel API key rules with status/keyword matching, configurable error thresholds, temporary auto-recovery, and permanent disable/delete actions.
- Local axo fork: single-owner UI (`axo`, port 18892) retains JWT login while removing multi-user/role/project administration screens and onboarding tours.
- Protected channels automatically provision one local site account for credentials without an explicit account selection, bind by exact credential digest, and stage account creation with the channel transaction; replaced credentials get a new account while retained bindings stay unchanged.
- Added local scheduled model monitor with per-target basic/IQ probes, 24-hour history, recent results and single-probe retry protection.
- Added per-channel OMP portable-history compatibility; only explicitly profiled OMP keys use it, and compaction/server references are rejected rather than silently discarded.
- This fork includes AGPL-3.0 Octopus-derived code; see `NOTICE-axo.md` and `licenses/Octopus-AGPL-3.0.txt` before redistribution.
- Added per-group channel participation switches: exclusion is scoped to the effective inbound model group and applied before affinity, rotation and fallback; manual channel tests remain available.
- Saving group participation locks only the channel being changed. Once the server confirms the write, its switch is ready again without waiting for a new group preview. Earlier reads cannot undo the confirmed state.
- Failover now demotes a failing channel within its routing group and upstream model. Successful traffic and matching monitor samples restore its rank without changing configured weights. The group list shows recent API outcomes, mean response time and measured time to first token instead of rank numbers and static weights.
- In failover mode, repeated slow completions can let a nearby channel go first. The speed adjustment accounts for output and reasoning, is capped, and recovers after faster requests or inactivity. Group previews separate it from failure penalties; saved weights, access and limits are unchanged.
- Tagged Gemini OpenAI-compatible channels can restore provider-issued tool signatures for Chat, Responses and Messages. Dudu uses the strict account proxy and a shared in-instance rolling rate limit; it does not require Magpie or the original AxonHub bridge.
- Channel creation and editing share a protocol-aware reasoning-effort selector. The request log and individual attempts distinguish confirmed fixed settings from client pass-through, even when request bodies are not stored. Old or unproven attempts are never labeled as locked.

- The channel table's Create time column can now be shown or hidden from Toggle columns; it remains visible by default.
- Navigation display preferences let each signed-in browser hide unused sidebar pages and restore defaults without changing permissions or route access. The settings page stays reachable; permission and instance-capability filters remain authoritative.
### Fixed

- Dashboard performance charts and fastest-model/channel rankings no longer repeatedly scan stored conversation bodies on SQLite. Retries contribute only their latest valid successful execution, including attempts with identical timestamps.
- Fastest-model rankings keep real samples when the model is absent from the catalog; optional catalog names no longer filter out passthrough models or duplicate samples from deleted entries. Empty windows report missing speed samples, while query failures offer a retry instead of a zero count.
- Channel lists default to name order so a site's newly-added accounts stay beside its existing channels. The former creation-time default migrates once; explicit header sorting remains available and routing weights are unchanged.
- Channel health history refreshes its time window while the page remains open, so a monitor sample that ages out is not left looking current.
- Native Gemini requests preserve Messages tool-result text blocks, failed results, call IDs and the user's follow-up in the same multipart user turn. A non-streaming panel test with no tools does not exercise this path.
- Channel model-price matching includes this instance's saved reference catalog. Bulk fill matches exact upstream model IDs and adds missing prices or billing items to the draft without replacing hand-entered items; saving remains explicit.
- IP and client-fingerprint protection labels represent independent saved settings, including fingerprint-only configurations. They do not claim measured transport isolation or exclusive public IPs.
- Before client output, OMP recovery honors the failed channel's explicit retry rules after its ordinary budget is spent. Raw HTTP error rules can match structured `error.message`; successful content is never searched. Hidden error wording does not substitute for recovery, and delivered text or tool calls are not replayed.
- Folded sidebar group labels no longer intercept icon-center hits. Clickable controls keep a pointer cursor, without changing editable input cursors.
- Request caller cells prioritize recipient and Key purpose, with creator audit information in details. Unassigned/shared usage remains unattributed; the dedicated `omp` Key may show its actual creator username without treating it as a recipient label.
- Moved the read-only channel-model association check from Models into Channels, with grouped searchable results and explicit direct/alias/prefix context. Missing model configuration is not automatically a routing or health failure.
- IQ monitor requests retain the configured channel-test system instruction when the task supplies its own question. Channel and per-key tests distinguish a Responses provider notice from a model answer before model-name remapping. Explicit client restrictions display as “Probe not applicable” and do not enter the failed-model removal or retry list. Authentication, rate-limit and timeout errors remain failures.
- Monitor is available to the owner on development, copy and server. Replica tasks start empty and are never seeded from development. Manual runs and explicitly enabled local tasks are separate from the pause on unrelated native background jobs.
- A canceled retry wait keeps the prior failure for diagnostics without delivering it as a new reply. Explicit final refusals retain their existing presentation.

- Reduced channel/request page load work without changing refresh intervals, pagination or visible history: lightweight alias/filter summaries, deferred unopened dialogs, stable table rows during probe updates, and selection-aware quota loading. Request label resolvers reuse authorized batched edges instead of issuing duplicate per-row channel/user queries; ambiguous aliases keep the original path. Shared user-query observers persist each user snapshot only once.

- Group member rows no longer expand: the channel, effective models, health and participation switch stay inline. A failed Dudu attempt excludes that site for this request, not the entire group. Portable turns can switch to an independent selected channel before output; pinned tests, bound history and policy refusals still return their own result.
- Group lists show recent success and timing in separate aligned columns on desktop and mobile; the timing column owns both mean response time and time to first token.

- Preserve Gemini tool-call thought signatures on their own call when aggregating streamed OpenAI-compatible Chat responses, including interleaved parallel calls. A tool signature is not promoted to message-level state.
- axo history compatibility now captures the inbound API format and derives every retry from immutable original history; same-protocol metadata and tool linkage survive while current-channel reasoning mappings and host prompts remain effective.
- Non-portable compaction/reference errors terminate all candidate retries with HTTP 400. Raw-history preservation also reapplies role-scoped prompt protection without changing opaque payload fields.
- Single-owner profile editing accepts a username rather than requiring an email, preserves an empty surname, and removes multi-user wording. Monitor detail blocks collapse without hiding failure reasons; exit and isolation labels use the selected language.
- Reworked the axo egress page into Octopus-style site groups, compact expandable account rows, branded persona tags and fingerprint cards. Owner-only display metadata is read from existing identity anchors and captures without creating identities or probing upstreams.
- Monitor task editing now supports searchable grouped explicit targets, scoped bulk selection and a selected-only filter; colored weekday/mode sections preserve scheduling and IQ input semantics. Client-profile controls are compact and explain the per-channel history switch.
- Corrected migrated site labels: accounts from the same provider share a group without changing bindings, credentials, identities, exits, or channel status.
- Egress client controls use bounded cards and a live history-enabled channel list. Channel exits show host-only summaries with larger redacted URL/UA tooltips; local checks have translated summaries.
- Egress runtime diagnostics now expose a compact table of the actual proxy endpoint, Codex installation/session identifiers, latest exchange status and connection counters; missing runtime observations stay explicit.
- Replaced account-row exit probing with the per-channel UA editor, removed meaningless numeric labels from monitor/client-compatibility views, and changed monitor target options to a responsive two-column searchable layout.
- Runtime transport and monitor UI labels are localized; the monitor keeps a channel identifier only in the channel-group heading, not in repeated target, model, credential or account labels.
- Channel table sorting now restores newest-created default order when cleared; equal ordering weights retain a deterministic channel-ID tie-breaker, and egress group/account rows expose blank-space drag targets with vertical-only movement.
- Inbound groups now separate recent actual attempts from current routing estimates, with session-context selection, native tie/jitter rank ranges and retry-boundary labels; previews remain read-only and never replay request bodies.
- Restored the missing sort-menu Hide translation and shortened Clear sort; session previews explain missing live affinity after cache expiry or restart instead of treating historical selections as future guarantees.
- Inbound group page was visually condensed: current candidates and recent actual calls use tabs, candidate rows show only position/name/status by default with expandable scoring details, excluded channels are collapsed, and preview explanations/conditions are tucked behind a disclosure. Desktop and 390px layouts retain the same read-only behavior without horizontal overflow.
- Fixed the recent-calls tab crashing when loaded requests rendered their session buttons; restored the missing UI import and added a populated-record rendering regression.
- Unified the temporary axo1 development changes into axo 二开 without replacing its current database, credentials, identity files or monitor tasks; desktop entry names distinguish it from AxonHub 原版.
- Channel duplication preserves exact credential-to-account bindings, including reordered multi-key credentials; explicit unbinding remains explicit and new credentials never inherit identity by list position.
- Current-candidate cards also show recent actual channels, so a recent routed channel remains visible even when the supplied preview context excludes it.
- Monitor actions use Response check / Answer check wording, compact target rows and expandable result details. Editing and scheduling changes remain available during a probe; the active probe retains its original configuration while later probes use the saved task.
- Monitor rotation retains the next target across edits and restores it from retained samples after restart instead of repeatedly starting from the first target.
- Fixed background monitor requests losing the Ent database context on a cold data-storage cache, which could panic and stop scheduling. Probe faults retain a failed sample and correlated stack log without terminating the whole rotation.
- Monitor latency displays consistently use seconds (up to two decimal places) in cards, result-button tooltips, sample details and history rows. All recent 48 result buttons wrap into visible rows without a horizontal scrollbar; sample ordering, colors, stored millisecond values and detail actions are unchanged.
- Restored the sign-in Remember me control with working persistence: checked sessions survive browser restarts, unchecked sessions stay in the current tab. Token and user data share the selected storage; sign-out clears both, existing persistent sessions remain valid, and passwords/JWT lifetimes are unchanged.
- Added an owner-only model pricing catalog sourced from models.dev, with manual refresh, adjustable automatic refresh, and a persisted last-good snapshot. Exact upstream model matches fill missing usage costs without replacing channel prices or recalculating history.
- Grouped the reference price catalog by provider with existing brand icons, expandable model lists, search that opens matching groups, and a two-column rate layout on narrow screens.
- Egress diagnostics now show the live transport ledger: model/channel, resolved exit, installation/session, sent and retained records, session count, failures, average duration, average first-token latency and latest exchange. Codex helper dials are no longer rendered as in-flight requests.
- Removed the egress page's rolling 24-hour channel statistics and its REST database query; persisted request history remains available through the request/analytics surfaces.
- Channel proxy cells and the proxy dialog share the resolved per-credential exit. A direct connection is labeled Direct, including an environment bypass. Under strict isolation the dialog shows the bound account's proxy separately from the inactive channel setting; missing exit data is not shown as Direct. Account summaries show UA inline with a separate Edit button.
- Monitor target selection now separates channel navigation from model and credential choices, with scoped search and selection and no internal IDs in target labels.
- Egress hints size to content and wrap long values; binding rows align credentials with site accounts. Transport averages display seconds. Monitor cards align model and Key with statistics and show only the latest results that fit in one row, with the newest on the right and no horizontal scrolling. Fingerprint cards show configured templates only.
- ZhiPu quota collection requires an official ZhiPu channel rather than a relay that uses a ZhiPu protocol adapter. Stale relay quota snapshots no longer reach channel and quota views.
- Fixed the site-account editor crashing on a failed save; it now keeps the form open and displays the API error. Restored the frontend type for the egress status response.
- The local copy mirrors the development runtime on release, including persisted channel states, while automatic monitor scheduling remains paused on the copy.
- Manual channel and key tests use the selected request project; unambiguous Default/sole-project resolution supports older admin clients. Success and failure records remain visible in the request source filter.
- Channel call-name filters have an independent persistent show/hide control. Groups use responsive master/detail navigation and one expanded channel detail at a time; removed the baseline session/path label.
- Upstream error presentation now honors hidden/custom mode on a cold API policy cache, in-band SSE/WebSocket failures, and non-stream aggregation. Raw administrative failures and actual failure outcomes remain intact.
- Replica-only releases leave development running, stage one shared frontend for both architectures, synchronize latest credentials and bindings, and preserve existing target enablement. Hidden-error presentation can be explicitly applied to replicas without changing the development policy.
- Group members use a width-aware two-column list with shared header/row tracks and sequential display numbers, instead of repeated rank ranges.
- Replica releases can explicitly enable the existing OMP pre-output error interception switch. Ordinary failed attempts stay private when a fallback succeeds; explicit provider policy rejections terminate without replay. Program-only copy upgrades preserve the existing database when business settings already match.

v0.4.0

- Introduced thread-aware tracing with zero-SDK integration and configurable trace headers
- Added trace visualization interface for following end-to-end conversations
- Added configurable data storage policies to keep or trim trace payloads based on compliance needs

v0.3.0

- Launched project workspace management with per-project API keys and dashboards
- Improved project-scoped permissions and usage insights

v0.2.0

- Added multimodal image generation via chat completions and image_generation tools
- Documented provider support and sample usage for image workflows

v0.1.1

- Add OpenRouter outbound transformer
- Support Google Gemini OpenAI compatible API
