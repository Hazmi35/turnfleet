# Surfaces

Each surface has its own reader and its own place where it is read. The rules in [`SKILL.md`](SKILL.md) apply to all of them. This file adds what each surface needs on top.

## Docs and the README

The reader arrives from a search or a link, in the middle of a task.

- The first one or two sentences say what the page answers.
- Headings lead with the keyword, stay under about 65 characters and are unique on the page. A link to an anchor then lands on a heading that makes sense alone.
- A command the reader runs is complete and copyable, in a fenced block with its language. Its output goes in a `text` block.
- A behaviour belongs to one document (`docs/architecture.md`, `docs/capacity-model.md` or `docs/limitations.md`). Every other document links to it.

## ADRs

The reader is a maintainer who asks why the tree is the way it is.

- Follow the shape of the existing records under `docs/adr/`: a status, a date, Context, Decision and Consequences.
- The title is the decision as a sentence ("A relay on a node with two addresses decides on the node which one it binds"), not the topic.
- Context gives the evidence that forced the decision: the version, the command, the output.
- Decision opens with the decision in one sentence. Consequences include what gets worse.

## Code comments

The reader is the maintainer six months on.

- A comment says why, or which invariant the code keeps. The code already says what.
- A doc comment opens with the name it documents and is a full sentence with a period (`staticcheck` checks the opening).

## API doc comments

`api/v1alpha1` comments become `docs/api.md` and the `kubectl explain` text. The reader is the person writing a `TURNPool`.

- The comment opens with the JSON field name as the subject: "relayPortRange is the pool's relay port space." (`kubeapilinter` checks it.)
- Then, as they apply: the unit, the default, whether it is immutable and why, and what happens at its limit.
- The kubebuilder markers follow the prose. A marker is not part of the sentence.

## Commit messages

The reader runs `git log` or `git blame` to learn why a line changed.

- The subject is a Conventional Commit: `type(scope): subject`, lowercase, imperative, no period. It names the change in domain words: "let a relay decide on its node which address it binds".
- The body opens with the problem (what was wrong, where it was seen), then what the change does, then what it rolls or costs. The new behaviour is in the present tense: "The relay now always advertises the ExternalIP."
- Lines wrap at 72 columns. The `Signed-off-by` trailer comes from `git commit -s`.

## Status conditions

The reader is a cluster administrator reading `kubectl describe` during an incident.

- `Reason` is an UpperCamelCase token that machines match on. It stays stable.
- The message is a lowercase sentence with no closing period: "2 of 2 relays are ready". It stays one clause chain: join clauses with a colon or a semicolon, never a full stop and a capital. The 25-word limit gives way to this.
- When the state is not the desired one, the message says why and what unblocks it: "the pool's auth secret could not be read, so the probe cannot authenticate".

## Events

The reader scans `kubectl get events` for what happened to a pool.

- `reason` is an UpperCamelCase outcome (`RelayDrained`). `action` is a verb (`Delete`).
- The message names the relay, then what happened, then the consequence: "relay %s drained (last known allocations %d) and its pod was deleted".
- An event is a `Warning` only when someone may need to act on it.

## Errors

Two readers: the cluster administrator who sees the chain in a condition or a log, and the person whose manifest a webhook rejected.

- A Go error string is lowercase with no closing punctuation, so it reads as one line under `%w` (`staticcheck` and `revive` check it). It stays one clause chain: join with a colon or a semicolon, never a full stop and a capital. A test skip reason may hold several sentences.
- A wrap names the action that failed, with its object: `deleting drained relay %s: %w`. The whole chain then reads as a path from the reconcile to the cause.
- A webhook message says what the field must be, not only that it is wrong, and why when the reason is not obvious: "a relay port range is required: capacity is the number of ports in it".

## Logs

The reader filters logs by key and value.

- The message is a constant, lowercase phrase: "draining a deleted pool". Values go in lower-camel key-value pairs (`logcheck` checks the pairs).
- Log the relay identity, not the whole object.

## CLI output and flag help

The reader runs `turnfleet-probe`, often from a script.

- Flag help is a lowercase phrase with no closing period. It gives the unit and the default when they are not obvious, and the reason behind a warning: "prefer --secret-file: a command line is visible to other processes".
- An argument error on stderr names the flag and what it needs: "--uri is required".
- Output a script parses (`--json`) keeps its shape across releases. Output for people may change.

## Issues

The reader is the person who picks the issue up, often without the history.

- Link to the document that owns a fact (`docs/versions.md`, an ADR) instead of copying it. A copy drifts from the source.
- The acceptance criteria stay a task list of short items.

## Known acronyms

Every reader of this repository knows these, so they are never expanded: TURN, NAT, TLS, UDP, TCP, IP, API, URI, JSON, YAML, CLI, CI, CRD, RBAC, CIDR, RFC, HTTP, gRPC, HMAC, ADR, e2e. Expand every other acronym on its first use in each document.
