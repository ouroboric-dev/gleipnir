---
title: Gleipnir architecture
status: draft
date: 2026-10-12
related: [https://github.com/ouroboric-dev/yggdrasil/blob/main/docs/2-engineering/specs/2026-10-11-yggdrasil-v0-spec.md]
style: reference
---

# Gleipnir architecture

The harness: agent adapters, the devcontainer sandbox driver, policies and the check runner.

## Responsibilities

- Turns a task into an agent session: assembles context, calls the adapter (`claude-code`,
  `opencode`, `pi` or `scripted`) and captures usage.
- Runs every agent session in one place, the `session` package (agent adapters spec §3). An adapter is a spec plus a
  driver. The driver builds the command, reads each output line and turns the whole stream into the result. The
  runner, `session.Run`, owns the rest, in this order: it refuses a task with no sandbox and bounds the context by the
  task's timeout; it asks the driver for the command, so a refused task leaves no transcript; it opens the transcript
  (mode 0750 folder, at most 16 MiB kept) and, if the driver is a `session.Starter`, calls `Start`; it runs the command
  in the sandbox and watches each line for the token cap, the turn cap and the silence guard; it picks the failure
  by a fixed order (token cap, silence, turn cap, infra or agent, truncated stream) and then asks the driver's `Finish`.
  `session.Driver` and `session.Starter` are the port; an adapter implements them and nothing else.
- Holds the silence guard while a tool runs. A driver reports `ToolStart` and `ToolEnd` on a line; while one or more
  tools are in flight the timer is held, and it starts again, from the full limit, when the last tool ends. An adapter
  whose tool never signals a start (`opencode` does not) is guarded on output alone. `session.ParseInactivity` reads a
  role's `inactivity` (30 seconds to 1 hour).
- Lists the adapters in `adapters.All`, in the order `claude-code`, `opencode`, `pi`, `scripted`. Each entry is the adapter's
  `Spec()`: its name, the protocol it speaks, the program it runs, how to build it from its settings and one place
  (`agent.Place`), whether it runs only in a sandbox, and the shape of its `options:`. It names no host and no price. A new adapter is a new package with a spec and a driver, and one entry in the list.
- Guards a `claude-code` session against silence when its role sets `inactivity` (`Agent.Inactivity`). It is off
  unless the role sets it; a pointer to 0 or no value means no guard. The runner applies it, and holds it while a tool
  runs.
- The `claude-code` adapter holds no credential (change credential-gateway-claude-code). A session's environment has
  `ANTHROPIC_BASE_URL` with its gateway's address and `CLAUDE_CODE_OAUTH_TOKEN` with its placeholder
  (`Task.Gateway`), beside the variables that the task allows, and the adapter reads no token. A task without a gateway
  is refused before anything starts. A task's list may name no variable that begins with `ANTHROPIC_` or `CLAUDE_`,
  not `OPENROUTER_API_KEY`, and no proxy variable (`HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY` and `NO_PROXY`, in either
  case). `gateway.Models` gives the full name of a role's model by the gateway's lists, and refuses one that they lack.
- Reads the script of a `scripted` role from its `options.script`, the path of the script file.
- Keeps in `modelfacts` the two tables that go by the endpoint's own name for a model (change model-endpoints).
  `ByMaker` gives what a program's own catalogue would know: DeepSeek wants reasoning in every
  earlier answer, and Claude wants marks for its cache. It also says when a name shows no maker. `AddedEffort` gives the
  field in which the pinned OpenCode puts an effort that nobody chose, for each of its two packages. Its rows are read
  again when the pin of OpenCode moves.
- The `opencode` adapter has one path for every endpoint (change model-endpoints, R10 and R11). `opencode.New` takes one
  place, and `Task.Gateway` is the only way out of a session: a task without one is refused before anything starts, and
  no key and no proxy variable is passed (`session.NeverPassed`, which every adapter with a session uses). The configuration names
  one provider, always `endpoint`, since opencode adds fields to a request by the provider's name. It has the gateway's
  address as it is given, with nothing added, the placeholder as its key, and one model with the facts of the place,
  since opencode's own catalogue knows nothing under that name. opencode adds `/chat/completions` to the address.
  - The kind of the endpoint decides the package: `@openrouter/ai-sdk-provider` at `openrouter`, and
    `@ai-sdk/openai-compatible` at an own one.
  - One word of effort is sent, or none when the place has none. It is `reasoning.effort` at `openrouter` and
    `reasoning_effort` at an own endpoint; `off` is sent as `none`. For a model of `AddedEffort`, the field that opencode
    fills by itself gets the same word, and a place with no effort is refused. The variants and the request for a title
    are off.
  - `privacy: strict` sets OpenRouter's settings on the one model that a session may call. An own endpoint gets none.
  - A session reports its tokens and no cost: opencode knows no price there, and the gateway counts the money.
  - Each session has `--thinking`, so the model's thinking is in the transcript as `reasoning` events; those are neither
    the answer nor usage.
- The `pi` adapter has one path too (R10 to R12), with the same rules for the gateway, the variables, the effort and the
  money. `models.json` names one provider, `endpoint`, of pi's general kind for the OpenAI protocol, with one model and the
  facts of the place. `privacy: strict` is `compat.openRouterRouting`, at `openrouter` alone. pi is told what
  `modelfacts.ByMaker` knows; where the name shows no maker it is told nothing, and `Spec.Remarks` says so.
- What the two programs really send is held by `adapters/integration_programs_test.go`, with the pinned programs in the
  work image and a stand-in endpoint in a container with no network: both packages of opencode load, each request has the
  chosen word of effort alone, none asks for a title, signed and encrypted reasoning comes back unchanged, and a picture
  is sent as `data:`. It needs an engine, so CI does not run it. **Run it whenever the pin of opencode or of pi moves;**
  its header has the command.
- Hands a session's typed output back (change typed-boundaries). A task with `Output` set gets one MCP server,
  `ygg`: Claude Code through `--mcp-config` (with `--strict-mcp-config` kept, so a leaf's `.mcp.json` is never
  read), opencode through the `mcp` key of its configuration (with project configuration switched off). Both start
  exactly `/opt/ygg/bin/ygg-submit` with no arguments and the contract in `YGG_OUTPUT_CONTRACT`. Each adapter
  reads its stream and sets `Result.Submitted` to the output document of the last `submit` call whose tool result
  was `accepted: the document is a valid <contract>`, alone or followed by a one-line note in parentheses; a call that named a draft file is read through the sandbox
  afterwards (`head -c`, at most 4 MiB, under `out/`), and a draft that cannot be read fails the session as an
  agent failure, with the reason. No accepted call leaves `Submitted` nil. Each adapter implements
  `gungnir.Submitter`; the scripted one by `submits: true` and a step's `submitted`. The scripted one reads
  images when its script says `images: true` (default false) and records each image and its size in the transcript.
  The `contract` package holds
  the suite every adapter passes. If a CLI cannot run the server, its adapter drops the config and Odin reads the
  strict whole answer.
- Reports a session that reached its turn cap without a valid `submit` call as failed, of kind `turn-limit`
  (change turn-cap), when its task has `Output` and `MaxTurns` set. `Summary` names the cap, `Output` holds the
  session's last text as its notes, and `Usage` is as counted. `opencode` decides by its steps: `Usage.Turns` plus
  `Usage.Compactions` at or over `MaxTurns`. A compaction of the context prints a step of its own and counts against the steps; one at the cap
  is followed by one more step, so the count can pass the cap (proof run 1 had 21 and 22 steps at 20). `claude-code` decides by a result of subtype
  `error_max_turns`, which holds no text: the notes are the text of the last assistant message that said
  anything. A session that submitted a valid output before its cap is a success, with `Submitted` set. A session
  without `Output` or `MaxTurns` is reported as before: `ok` from opencode, an `agent` failure from claude-code.
  The scripted adapter accepts `failure: turn-limit` on a result without `submitted`.
- Counts the compactions of an `opencode` session in `Usage.Compactions` (change compactions). In opencode 1.18.32's
  stream a compaction is a summary step (text, reason `stop`, no tool call) followed by one synthetic `text` event
  with `metadata.compaction_continue`. The adapter counts the marker and takes the summary step back: it is no turn
  and its text no answer. A closing answer has no marker. The scripted adapter takes `compactions` in a step's
  `usage`; `claude-code` reports none.
- Enforces the turn cap of an `opencode` session itself (B-228). `MaxTurns` also goes to opencode as the agent's
  `steps`, but that bounds nothing: from the step that reaches it, opencode 1.18.32 only adds a "maximum steps
  reached" notice to the request, still offers and runs the tools, and asks again for as long as the model calls
  them (751 requests in a minute at `steps: 2` against a stand-in model). The adapter reads the events as they
  arrive and ends the session, as at the token limit, at a finished step at or over the cap that opencode will
  follow with another because the step called a tool, or gave the finish reason `tool-calls` or `unknown`. The
  request opencode may already have in flight then is the one step past the cap, and its usage is not in the
  events. A closing answer, and a compaction with the step after it, call no tool and run on; should steps without
  a tool go on, the one that starts after `MaxTurns`+2 have finished ends the session. A session ended this way is
  reported as any session at its cap: `turn-limit`, `ok` after a valid `submit`, or `ok` without `Output`. The cap
  counts the steps opencode prints. It does not count a request
  it retries before a step starts, or a session that a shell command of the leaf starts.
- Ends an `opencode` session that goes silent (UI-D11). The runner applies the guard for the adapter and measures the
  time since the last write on the session's output stream; any output, even a part of a line, restarts it. Past `Config.Inactivity` (default 5
  minutes; a pointer to 0 turns the guard off; a negative time is refused by `New`) it ends the session as it does at
  the turn cap, and reports a `SessionError` of kind `agent` that says `no output for <time>`, so the caller counts a
  failed attempt. A silent session had burned 45 minutes, to the node's timeout, in the dry run of the design stage.
  The guard does not read stderr, and does not apply to a session the timeout or the operator ended first.
- Denies an `opencode` session the `task` tool, which starts a subagent, when it is read-only or has a cap on its
  turns or tokens (B-228): `opencode run` prints neither the steps nor the tokens of a subagent's session, so no
  limit of the adapter would see it, and `steps` does not bound it.
- Loads skills explicitly per task, from Havamal at a pinned version (spec §5.1).
- Runs commands in sandboxes and applies policies: devcontainer hardening, managed settings and
  the egress firewall (spec §6).
- Starts, beside the work container, the services a leaf's realm and the realms of the leaves it
  consumes ask for (a database, object storage), and opens their ports, and only theirs, to the work
  container through the firewall. The firewall also answers the work container's DNS queries itself, from
  the addresses it allows, so a name served from a large pool never resolves to an address the rules do
  not allow; it resolves nothing but the allowed hosts and the services' names, and sends no query of the work
  container on. A service's name and a gateway's are answered exactly: a name below one of them
  gets the answer of a name on no list. A container that comes back with another address is found by its name after
  the firewall's next refresh, which opens the address first. The firewall's own lookups ask one resolver for every
  name: the one inside the subnet of its default route, whatever
  internal networks it also joins, and the firewall's own DNS to any other address is dropped. So is all DNS
  that leaves for port 53 and is not the firewall's own. An address for a service or a gateway is opened, and given out,
  only when it lies in a subnet connected to an interface of the firewall with no default route, which is one of its
  internal networks, at the start and at each refresh. Any other is refused with a line that names it, and a name with
  no other address has none. These names are looked up in the engine's own domain, `dns.podman`. The services sit
  on an internal network with no route out, which the firewall joins, so none of them can reach the internet for
  a client. A spec with `Gateways` names the gateways of its sessions, one for each endpoint, all on the run's own
  network (changes credential-gateway-claude-code and model-endpoints): the firewall alone joins that network
  (`gateway`, external), which `Up` refuses unless `podman network inspect` says it is internal, and opens each
  gateway's name on its one port, as it does a service's. Nothing else on that network is open to the sandbox or
  resolves there, and nothing on it reaches into the sandbox. At a refresh all names resolve, or all keep the
  addresses they had: while one gateway is gone, another one's new address is not opened. No sandbox joins the network
  of a model server. Validate refuses any other external or named network, and any service but the firewall on the
  gateways'. A spec with none has the same files as before. Each
  sandbox starts on the stack layer its spec names, so leaves of different realms differ. A scratch sandbox holds
  one folder and no git directory: a planner's workspace (spec §3.3). A sandbox with no stack (a spec with no
  `Stack`, as a scratch session's) runs on Gleipnir's factory stack, the pinned Node image plus git
  (`FactoryStack`), under the factory layer: `FactoryImages()`, which a caller sets as `Config.Images`.
  `BuildFactory` builds both, pulling the Node image once.
- Carries `rg` 15.1.0 and `fd` 10.5.2 in the work image, in `/opt/ygg/bin`: OpenCode's `glob` and `grep` and pi's
  `find` and `grep` run them, and a session can't fetch them. Each is its maker's static build, pinned by version and
  SHA-256, and the tag hashes the pins. `rg` is the version that OpenCode would fetch. pi names no version of either.
- Carries `ygg-submit` in the work image: a stdio MCP server (`ygg`, protocol 2025-06-18) through which a session
  hands back its typed output. Its `submit` tool takes the output or a draft file under `out/` and its `check` tool
  takes a draft; for `ygg.contract/v1` both also take `openapi_file` (`submit {"openapi_file": "out/openapi.yaml"}`;
  a session of another contract is not shown it), a
  file whose bytes, UTF-8, are the OpenAPI text, checked as `{"openapi": <text>}` and read the same way by
  `submit.Document`, so a session hands in its document as written rather than retyped into a JSON string; both validate against the contract in `$YGG_OUTPUT_CONTRACT` (one of gungnir's `schema.Contracts()`,
  by its exact id; any other is refused) with ajv 8.20.0 and the schemas of gungnir's `schema.SchemaFS()`, answer
  `accepted` or the errors, and write nothing. The managed settings allow
  exactly that one MCP server, by command (`serverCommand: ["/opt/ygg/bin/ygg-submit"]`), because a name would admit any
  command a leaf's `.mcp.json` gave it. An adapter must start exactly `/opt/ygg/bin/ygg-submit` with no arguments and
  pass the contract in `YGG_OUTPUT_CONTRACT`. The ajv tree, and yaml 2.9.1 (no dependency, ISC), come from a lock file
  (`npm ci --ignore-scripts` at image build, never at run time; the lock holds those six packages and no more), and the image tag hashes the script, the ajv pin, both package files and
  every schema, and the prototype vocabulary. For `ygg.contract/v1` it reads the OpenAPI text with yaml into go-yaml's
  shape of nodes and runs every rule of gungnir's `APIContract.Check`, in gungnir's words: one OpenAPI 3.1 document of at
  most `MaxAPIContractBytes`, what go-yaml refuses as it decodes (a key used twice, an alias inside its anchor, too much
  aliasing), no YAML merge key `<<` anywhere, paths under `/api/` and `GET /api/healthz`, each path item in place (no `$ref`), an
  operationId on each operation (no spaces around it, at most `MaxOperationID` characters, a letter then letters and
  digits, used once, and not apart from another only in the case of its first letter), at least one answer per
  operation, ranges written `4XX`, and a reason code in each error answer through local `$ref`s (at most 16 hops) and
  merged `allOf`s. Where go-yaml v3's scanner reads YAML otherwise than the yaml package (tabs, keys that must close on
  their line, flow indicators, tags and anchor names read further, directives, escapes, the line breaks NEL, LS and PS), it
  reads the text as go-yaml does and refuses in go-yaml's words. Its parity test holds it to gungnir's corpus
  (`schema/testdata/contracts` in the gungnir module, read through the module): the same verdict on each case, and on
  each labelled invalid one the reason in gungnir's `schema/testdata/reasons.json`. What it still refuses and gungnir
  reads (nesting past the yaml package's stack, a tag with a `%`-escape, a flow scalar of two lines run into a colon, and
  more lines of a flow collection or a quoted scalar at column 0 than it indents: 100, fewer in a large text) is
  listed in a test; none is a false pass. Its requests are lines ended by `\n` alone, so a JSON string may hold U+2028
  and U+2029 as they are. For `ygg.ui-screen/v1` (and the screens of `ygg.ui/v1`) it also reads each prototype's markup with the rules of gungnir's
  `CheckPrototype`, in gungnir's words: the lists, one `main` in one page frame (`ds-page`), no navigation, `data-width` and
  `data-gap`, a logo named by its file of light mode, and the static rules (a paragraph of at most 30 words and a prototype of at
  most 90, one primary button in a `section`, a link beside a button in a row or a stack). For `ygg.ui-outline/v1` and
  `ygg.ui/v1` it holds the rules of the brief, the kinds of state and the shells, and reads each shell's header and footer as
  gungnir's `CheckShell` does, with the document's own screens as the pages a link may go to. The lists and limits come from
  `prototype-vocabulary.json`, generated from gungnir's exports (`schema.PrototypeElements()`, `PrototypeAttributes()`,
  `PrototypeImages()`, `DarkImage()`, `LayoutClasses()`, `MaxParagraphWords`, `MaxPrototypeWords`, `Densities()`, `StateKinds()`,
  `MaxStates`, `MaxDesignStates`, and Go's HTML entities; `go generate ./sandbox`; a test fails when the file differs) and baked
  next to the schemas. What gungnir's check takes from its context, the tool reads where the session has it. From Odin's
  copy of the design input in a design session's workspace, as it reads a draft: the classes a prototype and a shell may
  use, from `design/reference/components.css` as Odin's `design.Classes` reads it (the comments taken out, then every
  name after a dot); the steps `data-gap` takes, from the same file (each `[data-gap="N"]`, as gungnir's `GapSteps`); and
  the company's button variant, from `design/tokens.json` (`components.button`). With a file missing it does not say the
  rules that need it, and its answer says which. From a `ygg.ui/v1` document itself: its screens and its recipes, so in a
  prototype it refuses a link to no screen, a product component with no recipe or that the screen does not list, and a
  `data-part` that is no part of the recipe of a component around it (`data-part="root"` is one where the recipe has the
  part). A screen's answer (`ygg.ui-screen/v1`) holds no recipe and no other screen, and a screen session's workspace holds
  neither the recipes nor the outline: Odin gives them in the prompt. So of a screen's answer the tool refuses only what
  gungnir refuses whatever they are: a product component the screen does not list, and a `data-part` outside every product
  component. In both it refuses a listed product component the screen's main prototype does not show.
  Still only the engine's: for a screen's answer, whether a product component has a recipe, whether a `data-part` is a
  part of it and whether a link goes to a screen of the outline, which the tool's answer says, and what Odin's join holds
  the answer to in the outline (its state ids, the components the outline gives the screen); for every design, a mark of
  a company that has none and a recipe's token that `tokens.css` does not set.
  For `ygg.scenarios/v1` (change binding-contract-and-scenarios, CS-T09) `check` and `submit` also take `features_dir`
  (`check {"features_dir": "out/scenarios"}`; a session of another contract is not shown it): every regular `.feature`
  file of the folder, in the order of their names, each named by its file name, its bytes UTF-8 and at most 4 MiB in
  all, is a file of `{"files": [...]}`, and `submit.Document` reads it the same way (`submit.Features`). A folder, a
  link, a name that ends in `.feature` in another case, any other entry and an empty folder are each refused by name,
  never skipped. The tool reads the files with its own port of gungnir's reader (`Scenarios.ReadAgainst`, with
  `ParseStepPatterns`, `NewStepPattern` and `Match`), node's standard library only: the subset of Gherkin, compiled as
  `@cucumber/gherkin` compiles it (the Background's steps first, a doc string's indentation stripped, an escaped
  delimiter unescaped and a line that holds two refused), and the step patterns, a subset of Cucumber Expressions
  matched with the regular expressions gungnir copied from `@cucumber/cucumber-expressions` 19.0.0. It keeps which
  problems end the reading of a file and which do not, and lists them in gungnir's words and order. It reads the step
  patterns and the binding contract where the scenarios step's inputs `scenario_steps` and `contract` put them, in a
  scratch session's `inputs/` (`submit.ScenarioStepsFile`, `inputs/scenario_steps.txt`, and
  `submit.BoundContractFile`, `inputs/contract.yaml`, its OpenAPI text, read as the contract's rules read it), and
  refuses a step no pattern matches and an "I call" of an operation the contract lacks. A file that is not there skips
  its rule, and the answer's note names it: Odin's own check of the answer is the authority. A patterns file that holds
  no pattern, and a contract that does not hold, are refused. Its agreement tests run gungnir's corpus
  (`schema/testdata/scenarios`, read through the module, with each fixture's own `contract.yaml` in place of
  `answer/contract.yaml`) through both readers with and without each list, and many generated files through the port's
  section of the script alone, which must give the same scenarios and the same list of problems.
- Tears a sandbox down with `Down`: it removes the compose pod (`pod_` plus the project, which podman-compose makes
  and leaves behind, and `podman pod prune` keeps while it is Created; Docker's compose program makes none, and no
  pod is no error) by force, with its containers
  and their unnamed volumes, then the containers left by label (`rm -v`), then the unnamed volumes that are
  still there, then the networks. The pod goes first
  because `podman rm --depend` can report a running service as removed and leave it in the pod. An unnamed
  volume has no label, so `Down` lists those of its own containers before it removes anything. A volume with
  a name, or one that another container mounts, is never removed. One that stays, or a list that `Down` could
  not get, is a `VolumeLeftError` in the joined error. `OnlyVolumesLeft` says whether nothing else went wrong: the
  containers are gone then, so a caller warns and goes on. `Down` looks once more for the containers after `rm`,
  which can name one as removed that is not: one that is still there is an error of the ordinary kind, and so is a
  question about a pod or a network that the engine does not answer.
  `PodLeftovers` lists the factory's pods that hold no container, for `ygg doctor`, and `RemovePod` removes
  one, without force; `RunPrefix` ties a pod's project to a run id.
- Builds a realm's stack from the realm's build context (`BuildStack`, for `ygg sandbox build`): only
  from images pinned by digest and the Containerfile's own stages, with the isolated registry auth, and
  tagged with a hash of the context. The check scripts a realm bakes into its stack are read-only for the
  agent. A service may take the command its pack gives it, for an image that does nothing without one.
- Builds the model server's image (`BuildModels`, for `ygg models build`; local-models spec §3.4): llama-server
  from llama.cpp at a pinned commit, with CUDA for the architecture given (89 by default), and `ygg-modelgate`, on
  bases pinned by digest in `assets/Containerfile.models`, pulled with the isolated registry auth. `ModelsImage()`
  is its tag, a hash of that file, the entrypoint and the gate's source; `ModelsImageFor(cudaArch)` adds a CUDA
  architecture other than the default, so a build for another architecture has its own tag. The entrypoint starts llama-server on 8080
  and the gate on `YGG_MODELGATE_PORT`, and exits when either exits. The gate (`assets/modelgate`, standard library
  only) is the only path from a sandbox to llama-server: it passes `POST /v1/chat/completions` with no query and a
  JSON body of at most 32 MiB whose one `model` equals the allow file, which it reads on each request, and streams
  the answer. It answers 403 to any other method, path, query or model, to an upgrade (an `Upgrade` header, or a
  `Connection` header naming upgrade) and to a `Content-Encoding` other than identity; 413 to a body over the limit, 400 to a body that is not such JSON,
  503 for no allow file, an empty one, or 8 requests already in flight, 408 to a body not read within 60 seconds,
  and 500 if the read deadline cannot be set or cleared. The connection closes after every refusal.
- Grades a build (`Grade`, spec §11): builds the image of a benchmark task from its `environment/` folder
  (`BuildGrader`, with the rules of `BuildStack`, and a tag that is a hash of the folder), then runs
  `bash /tests/test.sh` in one container of that image, as `bash -c` with a tail that gives `/app` and
  `/logs/verifier` to the container's root (`chown -hR 0:0`, errors ignored) and exits with the suite's own
  status: the suite makes its user own `/app`, which on a rootless engine is a subuid of the host, and the
  host user could not delete the copy afterwards. A container stopped from outside (timeout, cancel, stdout
  bound) cannot run that tail, so `Grade` removes it and then runs a second, short container of the same image
  (`<name>-chown`, `--rm`, no network, the two writable mounts only) that does the chown. The container has no network but loopback and three
  mounts: `/app` (the project, read and write), `/tests` (the suite, read only) and `/logs/verifier` (an empty
  folder for the suite's own logs, which nothing reads as a score). It has the label `ygg.grader=<run id>`,
  and it is always removed, with its unnamed volumes, after a pass, a failure, a timeout and a cancel. `Grade` refuses a path it could not mount safely before it runs
  anything, and a `podman run` that exits 125, 126 or 127 is an error, not a result. An empty memory limit and
  zero CPUs mean no limit, for an engine that cannot apply one. `Grade` sets `YGG_SCORE_KEY` (32 hex characters, one per attempt) in
  the container and returns the container's stdout, whole and never mixed with its stderr, up to 32 MiB; over that it kills the process and
  returns an error and no result. `Grade` reads no score: the line the suite prints on stdout is the score, and
  Odin reads it. `GraderLeftovers` finds a container a killed run left, by its label, and `RemoveGrader`
  removes it.
- Runs checks. A check asked for its typed result (`checks.Spec.Typed`, the loop's ladder) gets
  `$YGG_CHECK_RESULT` and has its `ygg.check/v1` read back, guarded and bounded; any other command runs alone, with no
  environment of its own. `ygg-check-result`, in the work image, writes that result from a tool's machine output and
  keeps it under 768 KiB.

## Adding an adapter

An adapter is a package with a spec and a driver, and one line in a list. The runner, `session.Run`, does the rest
(agent adapters spec §3). `pi` is the first adapter built on the registry and the runner, and the notes below are what
it found hard.

### The parts

- The spec, `Spec()` of the package, returns a `gungnir/agent.Spec`: the adapter's name, `API` (the protocol it
  speaks, empty when it asks no model), `Program` (the name that the gateway's lists have for its program), `New` (builds
  the adapter from `agent.Settings`, one `agent.Place` and an `agent.Env`; its error refuses a run before it starts),
  `ReadsImages`, `SandboxOnly`, `Options` (the shape of the role's `options:`, nil when there are none), `Remarks` (what a
  person should know of a place before a run) and `Doctor` (warnings on the machine, each `<what>: <message>`).
- The driver implements `session.Driver`, four methods, for one session: `Command` (checks the task and builds the
  command, so a refused task leaves no transcript), `Observe` (reads one output line and returns a `session.Signal`
  with tokens, a turn, a turn-cap hit, and a tool's start and end), `Usage` (what a stream used so far, which may end mid
  line) and `Finish` (turns the whole stream, the exit code and stderr into the result, or a `*gungnir.SessionError`).
  A driver that needs something done in the sandbox first, such as asking the tool for its version, also implements
  `session.Starter` (`Start`). An adapter makes a new driver for each `Run` and calls
  `session.Run(ctx, t, driver, session.Options{...})`.
- One line in `adapters/adapters.go`: add the package's `Spec()` to `adapters.All`, in the order the schema names the
  adapters. `TestAllIsInTheOrderOfTheSpec` and the table in `TestCapabilityTable` take a new row for it.

### The stand-in

`gungnir/schema/schematest.Adapters` is what loaders and tests use when they cannot import `adapters`. It holds the
adapter's name in `Names`, and its answers: `Known`, `SandboxOnly` and `CheckOptions`. Change it in
gungnir, in the same task as the adapter, and re-pin gungnir in gleipnir. `TestStandInMatchesTheRegistry` in `adapters`
keeps the two equal: for each name in `All.Names()` (and one unknown name) and a table of options, it asks both and fails
on any difference.

### The goldens

A driver is tested with a fake sandbox that prints recorded output. Record the tool's streams once, from the real tool
against a stand-in model server on loopback, with made-up replies, and keep them under `testdata`. Each golden file under
`testdata/golden` holds everything a caller sees of one session: the result, the commands handed to the sandbox and the
transcript. `pi` holds a transcript as its size, lines and SHA-256, not its text, because a pi stream holds the system
prompt three times and the stream itself is in `testdata`. `GOLDEN_RECORD=1 go test ./pi` writes the files and a normal run
compares with them; `TestEveryGoldenFileHasACase` fails on a golden file that no case writes. Write the golden of a
failure case (a token cap, a turn cap, a quota error, a stream that never settles) as well as the success.

### What `pi` found hard

- **The submit bridge.** A session with a typed output needs the `ygg-submit` tools. opencode and Claude Code reach it
  through an MCP server. `pi` is started with `--no-mcp`, and its own MCP client was not used: pi issue #12238 says a
  connected stdio server can keep `pi -p` from exiting, which would be a wall-clock timeout on every role that submits,
  and the design did not measure it. Instead `sandbox/assets/pi-bridge.js`, a pi extension passed with `-e`, starts
  `ygg-submit` as a child, speaks MCP to it over stdio, registers each tool as `ygg_<name>` and forwards each call. An
  accepted `submit` result carries `terminate: true`, so the session ends with no further request. One copy of the
  validation stays in `ygg-submit`. Two things came from the real pi only: the bridge must not `unref` the child or its
  pipes (pi ended the process while a `tools/call` was waiting), and pi waits for an async factory function, so the
  tools exist when the first request is built.
- **The config script.** pi reads its models and settings from files; opencode takes them from `OPENCODE_CONFIG_CONTENT`.
  Rather than add file writing to the runner, `Command` returns `sh -c <script> pi-session <pi's flags>`. The script is a
  constant with no model name, address, key or task text in it: it writes `models.json` and `settings.json` from
  `YGG_PI_MODELS` and `YGG_PI_SETTINGS` into a folder in the sandbox's writable home and runs `exec pi "$@"` with
  `PI_CODING_AGENT_DIR` pointing there. `exec` matters: the sandbox kills pi directly at a cap, and no shell is left
  holding the output. A test compares the two files byte for byte.
- **JSON mode exits 0 on failure.** The exit code says only that pi itself did not crash. `Finish` reads the failure from
  the stream, in this order: the stream holds no `agent_settled`, then the last assistant message's stop reason
  (`error`, `aborted` or `length`), then a failed `auto_retry_end`, then a non-zero exit code.
- **Stdin must reach end of file.** pi reads all of stdin before it starts and hangs when stdin is an open pipe that never
  ends (pi#10415). The prompt is the whole of stdin (`Command.Stdin`), so it ends.
- **No turn cap.** pi has none, so `Observe` counts `turn_end` events and signals `TurnCap` when the count reaches the
  task's `MaxTurns` and that turn called a tool; a closing answer at the cap is left to run.
- **A session the runner capped never prints `agent_settled`.** The runner kills pi at the cap, so the first check above (the missing `agent_settled`) is skipped
  for a session the driver capped itself (or whose `turn_end` count is over the cap), and a session at its turn cap with
  no accepted submit is `failure.TurnLimit`.
- **Error text carries an HTTP status.** pi prints the provider's status at the start of an error's text (`500: {...}`,
  `429 Too Many Requests`). The driver passes that number to `failure.Classify` as the status, so the recorded 500 is classified as
  a transient failure and not, as the words alone would give, an agent failure.
- **pi guesses what a server takes.** It goes by the provider's name and the address, and both are ours. So `models.json`
  holds every such field for every place (`compatEntry`), and pi 1.10.0 is asked for the effort in one of two formats:
  `openrouter` sends `reasoning.effort`, and `openai` sends `reasoning_effort`. The first sends `none` for the level
  `off`; the second needs `thinkingLevelMap: {off: "none"}` for it. A place with no effort has the format `openai` with no
  effort supported, at `openrouter` too, since nothing else sends no effort at all.
- **A retried error is no turn.** pi prints a `turn_end` for each failed attempt before it retries. The driver reads
  line by line and cannot see the `auto_retry_start` that follows, so it counts no turn whose assistant message has the
  stop reason `error`, in the runner's count, in `Usage.Turns` and in the turn limit. A session that ends on an error
  fails whatever its count.
- **Reasoning tokens.** pi's `usage.output` already holds them (measured against a stand-in server, not the real
  `llama-server`), so the driver never adds `usage.reasoning`.

### What should move into shared code

Two things are written for `pi` alone and a second adapter that needs them should share them, not copy them:

- **The files-writing script.** The script that writes configuration files from the environment and `exec`s the tool is
  generic apart from the two variable names and the final command. A second adapter that cannot take its configuration
  from the environment should reuse it from `session` or a package beside it.
- **The bridge pattern.** The extension that starts `ygg-submit` and forwards its tools is pi's API around a generic
  MCP-over-stdio client. Another tool with an extension API but no usable MCP client would need the same bridge, with the
  tool-registration calls changed.

## Gateway

The gateway (changes credential-gateway-claude-code and model-endpoints) holds the credential of one endpoint outside
the sandbox and checks what a session sends. An endpoint is where models are served. It speaks the protocol of `claude`,
or that of `openai` at every other endpoint. The folder `gateway/` is guarded. It holds the lists in `lists/`, the
program in `program/` (the standard library only, so that the image is built from its source) and the package that
starts it, which shares no code with the program. The program passes the requests of a live session to its endpoint, and
nothing else.

- **The lists** say, for each path (`/v1/messages` and `/v1/messages/count_tokens`), the query, the request headers, the
  values of `anthropic-beta`, the fields and types by place and the places of free data. They also hold the full name of
  each alias and the full names a role may give (`gateway.Models`). Each entry says which part of the recording showed
  it. `scripts/ygg-gateway-record.sh --lists` of yggdrasil writes the file; a move of the Claude Code pin needs new
  lists (`TestTheListsNameThePinnedVersion`). A file with an unknown key, a key twice, an entry with no origin, or parts
  of the recording that were not both made with its version does not load.
- **The check** passes a body only when it can place all of it on the lists of its path: one JSON object in UTF-8, no
  key twice and no more than 128 deep; every field, every type and every value of `anthropic-beta` listed; `model` one of
  the session's names, and no other field that names a model. A place that the lists hold something under takes what
  they hold, a list of objects, an object, or a string where they say so; any other place takes a plain value or an
  empty list. A `role` is `user`, `assistant` or `system`, and `stream` a boolean.
  The check does not go down into a field or a type that the lists do not have, so its time grows with the size of the
  body alone; a key twice or a way out inside one is not looked for, and the body is refused for the field or the type.
  An object outside free data with more than 64 members is refused.
- **Free data** is the input of a `tool_use` and the schema of a tool: the check does not look into them, and the lists
  can name no other place.
- **The ways out** are refused whatever the lists say, and lists that hold one do not load: a tool with a type other
  than none or `custom`, the fields `container` and `mcp_servers`, and a `source` of the type `url` or `file`.
- **The path of openai** is `POST` to `chat/completions` below the endpoint's path, with no query; so a session's
  address holds that path too. There is one file of lists for each program (`opencode`, `pi`) at each kind of endpoint
  (`openrouter`, `own`), `lists/PROGRAM-KIND.json`, and `-lists` is given once for each file. A program without lists
  gets a 403. A file names the program, the kind, the versions, the roles, whether the program sends signed reasoning
  back (`signed_reasoning`), and by place the headers, fields, types and free data. A type `(a string)` or `(null)` says
  that a place with a list or an object may hold one, and `(a string)` at a place that ends in `[]` says that it is a
  list of strings. The check is that of the lists of Claude Code, with one model for a session. Free data is the
  `parameters` of a function, which must be an object, and the `arguments` of a call, which must be a string. pi sends a
  reasoning detail back as it came. So when a server puts a key of its own on one, the next request of pi has a field
  that no list holds, and that request and each later one of the session are refused.
- **The lists of openai** are made from the records alone. Those at `own` come from a `llama-server` and a stand-in.
  Those at `openrouter` come from OpenRouter itself and a stand-in. The recording at OpenRouter holds no signed or
  encrypted reasoning, so the entries for that (`signature`, `reasoning.summary`, `reasoning.encrypted`) and for the
  marks of a cache (`cache_control`) have the origin `stand-in` alone: they were not seen with OpenRouter. The
  recording showed no place there that the stand-in had not. A gateway for a kind of endpoint without lists ends at its
  first line with "it has no lists for this kind of endpoint". The records are in `gateway/program/testdata/recording`.
  `TestTheListsAreOfTheRecords` works the lists out of the records again, so an entry that was changed by hand fails it,
  and so does a program at a kind of endpoint with no lists or with half a recording. `TestTheChatRecordingPasses` passes
  each recorded request, and refuses it with one more field in any object, and in a strict run without one of the three
  settings. A move of the pin of OpenCode or pi fails `TestTheListsNameThePinnedVersion` until the lists are new. To
  make them again:
  1. Record in yggdrasil as its `scripts/README.md` says ("When the pin of OpenCode or pi moves"). A person runs the
     part at `openrouter`, since it costs. A program at a kind of endpoint needs both parts, `provider` and `stand-in`,
     and a part may be in more than one folder.
  2. Remove the program's old folders in `gateway/program/testdata/recording`. For each folder of the records make one of
     the same name there, with `about.json`, `recording.jsonl` and `sessions.jsonl`
     (`cat session-*.json >sessions.jsonl`).
  3. For each program and kind, run `scripts/ygg-gateway-record.sh --lists FILE --program PROGRAM --endpoint KIND` of
     the yggdrasil checkout that holds the records. FILE is the full path of `gateway/lists/PROGRAM-KIND.json` here.
     Remove that file first, so that nothing old stays in it.
  4. Read the difference, since the lists are the guard, and run `go test ./gateway/...`. The build and the start take
     each file in `lists/`. A file with a new name goes into `TestTheTag`, `TestTheArgumentsOfTheStart` and
     `TestGatewayHoldsTheTokenAlone` (an engine) too.
- **What no list opens there:** a field for other models or a route to them, `plugins`, a search of the web,
  `extra_body` and the options of a provider; a tool that is not of the type `function`, under any name that ends in
  `tools`; a picture or a file that is not `data:`, by an address or a path; and a model's name that lets the provider
  choose (`openrouter/auto`, all of `openrouter/` at `openrouter`, a preset) or that ends in `:online`, also when
  `begin` gave it. A name counts in any letter case and joint, such as `webSearchOptions`. These are words, so they hold
  no name that nobody thought of: who reads new lists is the guard for those. A name that the check goes by, such as
  `type` or `provider`, passes in its own spelling alone, and a key that is there twice in two letter cases is a key
  twice. Two efforts that differ are refused wherever they are, and an effort is a string. In a strict run a request to
  `openrouter` needs `provider` with `data_collection: "deny"`, `zdr: true` and `allow_fallbacks: false`.
- **Feeding.** The program is started as `ygg-gateway -network <the run's internal network> -port <port>`, and reads one
  JSON object a line from standard input, each with one key: `endpoint` (the first line, once), `addresses` (IPv4),
  `begin` (`placeholder`, `name`, `program`, `models`; one model but at `claude`), `end` (`name`) and `beat`. `program`
  is `claude-code` at `claude`, and `opencode` or `pi` at the others. It writes `{"ready":{}}`, `{"begun":{"name":...}}`
  once a request with the placeholder of that `begin` is accepted, so who sends a `begin` waits for it before the
  session starts, and `{"ended":{"name":...}}`. A credential has at least 20 printable ASCII characters and no space; a
  placeholder 22 to 256 characters of base64url, and it is taken once. A line that is none of these, or breaks one of
  these rules, ends the program. It gives a reason of its own on standard error and quotes nothing of the line.
- **The endpoint** has a `kind`, a `credential` (`null` says that there is none) and `strict`, whether the run is; a
  line that leaves one out is refused. The kinds `claude` and `openrouter` need a credential and take no address: the
  program has their two addresses, on port 443. The kind `own` has either `address` (`scheme`, `name`, `port`, `path`)
  or `socket` (`path`), which says that the endpoint is reached through the socket at `/endpoint.sock`, over http, with
  `localhost` as its host; it then takes no `addresses`. An address is taken in the one form that Gungnir gives a `url`:
  a name in lower case with no dot at its end, or an IPv4 address in full, and a path with no slash at its end. The name
  of a known endpoint is refused, at any port. An `http` address is refused with a credential, and in a strict run.
- **Listening.** At the first beat after the endpoint and its addresses it listens on the machine's one address in the
  network, and closes a connection from outside it with no answer. So a gateway that is started again takes the live
  sessions before it says `ready`. A request without the placeholder of a live session, as `Bearer` in
  `authorization`, gets 401 before any of its body is read. The comparison takes constant time. `end` cuts the
  session's open requests. Go's server answers some malformed requests itself (400, 417, 431, 501, 505) with fixed
  texts, before the placeholder is looked at, and closes the connection.
- **Passing.** It passes `POST /v1/messages` and `POST /v1/messages/count_tokens` with the query `beta=true`, when the
  check takes the body. The request to the provider has the endpoint's credential, or no `authorization` when there is
  none, the body's bytes, the headers of the list, `content-type: application/json` of the gateway's own and the
  `oauth-` value of `anthropic-beta`. No redirect is followed. It dials only the socket, or the addresses that were
  given on the endpoint's port. Once the addresses change, no new request uses a connection to an old one; an answer
  that is open comes whole. Over https it takes a certificate of the endpoint's name alone, which nothing switches off.
  It looks up no name and uses no proxy.
- **The answer.** Its status and headers go back, but for the headers of the connection and those that name an address:
  `location`, `content-location`, `refresh` and `alt-svc`. No trailer goes back. The gateway asks for no compressed
  answer and refuses one, also one that does not say so: with a credential an answer that is not UTF-8, or holds a zero
  byte, is cut. It cuts an answer that holds the credential in a header or in the body, plain or as JSON may write it,
  before a byte of it passes. The lines of one header count as one, also a folded one. A body that is no
  `text/event-stream` is read whole first, up to 4 MiB, and of a stream no more than that is held. A stream passes event
  by event, and the texts of the pieces are read as one, so that a credential in two of them is found. One that a server
  splits over two events outside a text of the model, such as an error's message or an id, is not looked for: no event
  holds the whole of it, and only a server that does this on purpose sends it so, and that server has it anyway. So an
  event waits until its text went on for as long as the credential is, until another text began, or until the end. It
  waits whatever it holds: a wait for the credential's beginning alone would tell a session whether a guess is right.
  Comments and pings pass at once, after the search for the credential, so that a session sees a silent model live. All
  else keeps its order, and a stream its bytes, however its lines end. At `openai` an answer with a 2xx is whole when a
  stream had `[DONE]`, or a `finish_reason` and then its end, or when a body is one JSON object. Any other end is a
  `cut`. A session reads one of a few fixed texts, with the status 502, when nothing of the answer passed yet; else its
  connection breaks.
- **Refusals** have the form of an error that the endpoint's protocol has, and a text that begins with `ygg-gateway
  refused`: 401 for the placeholder, 403 for a method, path, query, upgrade, encoding or what the check finds, 400 for a
  body that is not such JSON, 408 for a body that takes more than 60 seconds, 413 for a body over 32 MiB or a check over
  30 seconds, and 503 past what a session may have open: 4 requests, and 32 MiB of bodies. A name that came from the
  session is shown with each placeholder replaced, cut to 80 characters, and with control characters as `\u....`.
- **Connections,** also with no placeholder: 64 open from one address and 1024 in all, a head of at most 12 KiB, in 5
  seconds. Each sandbox reaches the program from an address of its own, so one that opens all it may takes a
  sixteenth, and shuts out no other.
- **Reports.** `answered` (session, path, model, status, the error's type, and for a 429 the value of
  `anthropic-ratelimit-unified-status`), `refused`, `cut` (the answer broke off, or may not pass) and, after `end` and
  the session's requests, `ended` with the session's counts and last answer. No request of the session is sent after
  `ended`. For a session it does not know, `ended` says `unknown` and holds neither.
- **Reports of openai.** Each request that was sent gives one line, when all is over: `cut` (with `cut: true`) for an
  answer that is not whole or may not pass, else `answered`, also when the session ended or went away before the answer
  did. Both hold the status, when one came, the `size` of the request in bytes, and `spent`: the `tokens` (`input`, of
  which `cached` and `cache_write` are parts, and `output`) and the `cost` in dollars that the endpoint reported. Each
  is null when it reported none, or something that is no number from 0 up, and when the answer was not whole. With a key
  of the operator's own at the provider the cost is the fee and the upstream part, and null without that part, or when a
  cost of 0 stands beside an upstream part and nothing says whose key it was. Of a usage that comes more than once the
  largest counts. An error inside an answer with a 2xx is `error`, with its `code` from 400 to 599 or null; an empty
  text or `false` is none. `ended` holds the sum in `spent`. A request for which no connection was made gives a `cut`
  with none of these. No line holds a word of an answer.
- **Signed reasoning.** Where the lists say that the program does not send it back, the first answer that holds an entry
  of `reasoning_details` with a `signature` or `data`, or of the type `reasoning.encrypted`, gives `signed-reasoning`
  with the session's name, once and before the answer passes. No other field is looked at, such as a `thought_signature`
  in a call. Each further request of that session gets a 403.
- **The small request** is the gateway's own. The line `small` (`model`, `program`, and `effort`, which is `""` for none
  and else the word that the server gets) asks for one, once the endpoint has its addresses. At `claude` it counts the
  tokens of one word. At `openai` it is one word and one tool, with an answer of at most one token, or of 16 at
  `openrouter`, where some models take no less, and with the strict settings in a strict run. It may take five minutes
  in all; a 429 and a 503 are tried again after five seconds each, and count when no later try gets a status. They go
  one after the other. The answer `small` holds the three words, `passed`, the `status` when one came, and `error`,
  `size` and `spent` as above, the last as the sum of the tries, or null when the last try may have cost something and
  did not say it. `signed_reasoning` says that the answer held some that the program would not send back. A name that
  lets the provider choose the model, or that ends in `:online`, is not sent, since each request of a session with it
  would be refused: `refused` then says so. It passed when a 200 came with one whole answer and no error in it.
- **A rejected credential.** At a 401 to a session the program sends the small request itself, with that session's model
  and no effort: at most once a minute, with one try and 15 seconds. A 401 to that request, and nothing else, makes it
  say `rejected`. No other act of a session causes one. At `openai` it can cost some tokens, so a `small` with
  `confirms: true` reports it; `ended` comes after it.
- **The end.** The program ends, and so cuts what is open, when its standard input closes or when no line came for
  eight seconds; it waits at most a second for who reads the reason. Before it reads a line it sets its core limit to
  0 and makes itself not dumpable: no other process of its user can open its memory, and no core handler gets it.
- **Its environment** changes neither what it trusts nor where it goes: before anything else it clears
  `SSL_CERT_FILE`, `SSL_CERT_DIR` and `GODEBUG`. It uses no proxy, and drops what Go's libraries would log.
- **The image** holds the program, the lists and the certificates of the public authorities, and nothing else: no
  shell and no variable. Its builder is pinned by digest, and its tag is a hash of every input. `gateway.Build` makes
  it, with no network in the build and no image of a stage left. The build runs the program on the lists, so lists that
  the program would not take make no image. A start builds and pulls nothing.
- **The start** (`gateway.Start`) runs `podman run -i` in the foreground with a new name, on the run's internal network
  under the name that sandboxes use, and on the engine's default network as the way out. The container has the label
  `dev.ouroboric.ygg.gateway` with the run's id, no mount (but see the socket below), no published port, no capability, no new privileges, a
  read-only file system with no temporary one, the user 65534, at most 256 processes, a core limit of 0, no engine log,
  no proxy of the host, and of the environment only what the engine always sets (`HOME`, `HOSTNAME`). Its memory, swap
  included, is 128 MiB and 128 MiB for each session that can be live. The client gets the environment that the caller
  gives and no other; `Build` and `Start` refuse one without `CONTAINER_HOST`. When the client has ended, or was killed
  because the caller gave up, the wait for its output ends after 10 seconds, so a process that it left behind holds
  nobody up; the call then fails. Who reads the output of a started gateway sets a limit of their own. `Address` gives
  the address on the run's network, which a later start takes again. `Remove` closes the input before it removes the container, so a gateway that
  the engine makes after it ends by itself. The errors of `Start`, `Build`, `Address` and `Remove` hold the engine's
  text.
- **With a socket** (`Spec.Socket`, for a server on the operator's machine) the container joins the run's internal
  network alone, and has one mount, that socket, read-only, at `/endpoint.sock`. All else is the same. `Start` refuses a
  path that is not absolute and clean, or holds a comma, a quote or a control character, which could make a second mount
  of it; any name but `ygg-relay-<run>-<8 hex digits>/socket`, which Odin's `internal/relay` gives the sockets of this
  run; anything there but a socket, a link too; a folder of the socket that is not the caller's with mode 0700; and a
  path with a link in it, or that another user can change. So nobody else can put another file there between the check
  and the mount. The mount asks for a private SELinux label, as a leaf's does; no machine that enforces SELinux was
  tried. No message of this check holds the path.
- **Why it ended** is the exit code (0 closed input, 1 a failure, 2 the arguments; other codes are the engine's) and the
  last line of standard error, of which 4 KiB are kept. It is shown when it is one of the program's reasons, and as
  `unknown reason` when it is anything else.

## Depends on

- Gungnir.
- Podman and the devcontainer CLI on the host.

## Source

The v0 engineering spec, §2.1, §5, §6. When this page and the spec differ, the spec wins.
