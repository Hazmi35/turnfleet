---
name: plain-prose
description: Plain prose a reader understands on the first read. Use when writing or reviewing docs, ADRs, the README, code or API doc comments, commit messages, condition, event, error or log messages, or CLI output.
---

# Plain prose

Write so that a reader understands the text on the first read, without losing a fact, a caveat or a number. Plain is not simpler: an expert and a newcomer both follow it, and neither reads a sentence twice. Many readers of this repository read English as a second language or through a translation tool, so write for them too.

`AGENTS.md` holds the hard writing rule (under Conventions) and the words (under Glossary). This skill is how to meet them.

## Steps

1. Name the reader and what they must know or do after reading: a cluster administrator debugging a pool, a reviewer, the maintainer six months on, a coding agent. Write that and nothing else.
2. Read `.agents/skills/plain-prose/SURFACES.md` for the surface you are writing (docs, ADR, comment, API field, commit, condition, event, error, log, CLI, issue). Then draft with the rules below.
3. Review the draft with the four RASA passes, in order. The draft is done when a confirming round (see Review: RASA) reports nothing.

## Writing rules

### Structure

- Conclusion first. The document, each section, each paragraph and each sentence open with the point. Detail and background follow.
- One idea per sentence, one topic per paragraph. A sentence with two ideas becomes two sentences.
- Aim for 12 to 20 words a sentence and split anything past 25. Vary the length so the text does not drone. Quoted evidence, command output, code, table cells, URLs, path lines, `nolint` lines, and an ADR's status and date lines keep their shape. A list of names is a list, not a long sentence.
- The actor is the subject: "the controller deletes the pod", not "the pod is deleted". Keep the passive only when the actor is unknown or does not matter.
- A numbered list when order matters, a bulleted list for peers, a table when items share attributes. A sentence that holds three or more figures becomes a list or a table.

### Words

- One exact word, kept. Use the Glossary term every time: a synonym makes the reader ask whether it names a second thing.
- The everyday word: use (not utilise or leverage), help (not facilitate), start (not initiate), about (not regarding), to or so that (not in order to), show (not surface or demonstrate).
- A word with a domain meaning keeps only that meaning. "Address" is an IP, so the verb is "fix" or "handle". "Replicas" is only a Kubernetes count: `spec.replicas`, the manager Deployment, and "replicas behind one address add nothing". "Drain", "allocation" and "pool" mean what the Glossary says, and so do "operator", "controller" and "cluster administrator".
- Literal over figurative. Idioms and metaphors (seamless, robust, under the hood, out of the box, low-hanging fruit) cost a non-native reader and a translation tool the most. Name the property instead: "survives a node restart", not "robust".
- Every word carries meaning. Cut quite, various, simply, just, basically, note that, it is worth noting, going forward. "Simply" and "just" also tell a stuck reader that the step was easy.
- An acronym is expanded on its first use in a document, unless it is in the known list in `SURFACES.md`. A product name is expanded the same way, and the vendor never goes before an abbreviation that already holds it ("GKE", not "Google GKE").
- "For example", "that is" and "and so on", written out. The same for "and/or" (pick one, or say both) and "&".

### Respect

- Describe the state, not the reader's mistake: "the secret has no `key` entry", not "you forgot to set `key`".
- State a consequence before the action that causes it. A page that deletes a pool first says that live allocations end.
- Severity lives in the fact ("every relay in the pool is unreachable"), not in capitals or exclamation marks.
- Inclusive terms: allowlist and denylist, primary and standby (replica is taken), placeholder, smoke check. Singular "they" for a person. A condition is a fact about a system, never a metaphor drawn from a body or a mind.

### Numbers, dates and units

- A unit on every quantity: `30s`, 250 ms, 48 ports.
- A count with its total: "12 of 48 ports in use". The API carries no ratio, and the reader can check a count. Give a total only when it counts the same set as the number; otherwise keep the bare count.
- A large number with what it means: "16,384 ports, so at most 16,384 allocations on that address".
- Ranges in prose with "to": "ports 49152 to 49199". Inside backticks, the form the config takes: `49152-49199`.
- Dates in ISO 8601 (`2026-11-03`) and times in 24-hour UTC with the zone (`14:00 UTC`). Both read the same in every locale.
- Words for one to nine in running prose. Numerals for 10 and above and for anything with a unit.

### Form

- UK spelling, as the repository already writes it: behaviour, honour, labelled, synchronisation. Keep a US form the repository or its ecosystem already fixes: license, `LICENSE`, identifiers and API names.
- Sentence case for headings, with no closing punctuation.
- Bold only for a lead: the term of a definition item, or the label of a list item or paragraph (a step, a rejected option, a decision). Emphasis comes from the order of the sentence, not from bold, italics or capitals.
- Link text names its target: "the drain ADR", never "here".
- Name the thing, not its position: "the `Ready` condition", not "the condition above".

## Review: RASA

RASA is a four-pass review. The name is the Indonesian word *rasa* (taste, feel, sense), and each letter is one pass. Each pass looks for one class of problem, so a pass that finds something fixes it before the next pass starts.

1. **Rhythmic** (*ritmis*). Read the text as if aloud. Mark every place you stumble, re-read or run out of breath: that sentence is too long, too nested, or the same shape as the three before it.
2. **Accurate** (*akurat*). Go word by word. Each word means exactly what you intend, brings no extra connotation, and matches the Glossary. Each claim about behaviour matches what the code does today.
3. **Substantive** (*sarat makna*, full of meaning). Ask what each sentence adds. A sentence the reader loses nothing without goes. A long section that says little shrinks to the line that matters.
4. **Authentic** (*alami*, natural). Read it as its reader. It sounds like an engineer explaining the system to a colleague, not a template, a press release or a translation. Formal is fine and stiff is not: "you can drain a relay at any time", not "draining of the relay may be performed at any time".

A round is a full read of the whole file, not of the lines just edited, and not a scan. The confirming round is done by a reader who reports and does not edit. The file is done when that round reports nothing.
