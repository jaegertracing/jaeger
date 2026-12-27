# ADR-000: The RFC and ADR Process

- **Status**: Accepted
- **Created**: 2026-12-26
- **Last Updated**: 2026-12-26

## Context

Some design decisions in Jaeger and Jaeger UI outlive the pull requests that deliver them. A proposal of that size needs to be discussed before it is built, and a later contributor needs to know what was decided and why. A document that does both jobs serves neither well, because a proposal carries alternatives and a plan that a reader of the outcome does not need.

## Decision

Both repositories keep two kinds of design document:

- A **Request for Comments (RFC)**, in `docs/rfc/`, describes a problem, surveys the solution space, and proposes an approach, so that the approach can be discussed and revised before it is built.
- An **Architecture Decision Record (ADR)**, in `docs/adr/`, records an architectural decision that has been taken, with its context and consequences, or documents the design of an implementation that exists.

This ADR holds the rules and workflows for both, and the README of each directory is its index.

### RFC or ADR

Write an RFC when the work has not been decided yet. Write an ADR when you are recording an outcome: a decision already taken, or a design already in the code.

| | RFC | ADR |
| --- | --- | --- |
| **Purpose** | Propose an approach and invite comment before building it | Record a decision already taken, or document a design already in the code |
| **Written** | Before the work | At or after the decision |
| **Voice** | "This RFC proposes…", alternatives weighed, one recommended | "This ADR records…" or "This is how it works", with consequences |
| **End state** | Implemented, superseded, or abandoned | Superseded by a later ADR |

### From proposal to record

An RFC starts as a proposal, open to comment and revision. Once its approach is adopted, the RFC is also the plan for the work: it splits the implementation into milestones that ship independently, listed in an `Implementation Plan` or `Roadmap` section, and for a long effort also in a status summary near the top.

The pull request that delivers a milestone updates the RFC in the same change. It marks the milestone ✅, links itself on that milestone, and updates the `Status` field. The ✅ goes at the start of the bullet, before the bold label, and the link stays inside the text; a document that places the ✅ differently is normalized in the same change. The `Status` field holds no links: it gives the status and at most the milestones that are done ("Partially Implemented, M1–M4 done"). Links to other documents go in their own header fields.

When all the work is delivered, the status becomes Implemented. An implemented RFC still holds the trade-off analysis and the milestones, which a reader who wants to know how the system works does not need. If the resulting architecture is worth a lasting reference, the RFC graduates: a new ADR states it, and the RFC stays as the record of how the design was reached. The header of each then links the other, in a `Graduated into` field on the RFC and a `Graduated from` field on the ADR. [RFC 0006](../rfc/0006-unified-elasticsearch-client.md) and [ADR-012](012-unified-elasticsearch-client.md) are an example.

Graduation is optional. An RFC may also be superseded by a later RFC, or abandoned, and in both cases it stays in its directory as a record of what was considered.

### Editing after merge

An RFC keeps changing while it is implemented: as long as its status is Draft or its milestones are in flight, it is rewritten when implementation changes a decision. An implemented RFC is not rewritten to track the code. An ADR is extended in place when a change reverses none of its decisions.

A change of design that a document may not absorb, because it replaces a decision of an ADR or comes after an RFC is implemented, gets a new document. The new one states the new decision, the status of the old one becomes Superseded, and their headers link each other in `Superseded by` and `Supersedes` fields.

A rewritten RFC states the new decision and does not narrate its own history. A rejected approach goes under the alternatives, with the evidence that ruled it out, only if a reader of the final design would propose it again. When an ADR is extended, the addition is dated, `Last Updated` changes, and the original Context and Decision stay as they are.

A document filed as an ADR that is really a proposal is split: the proposal moves to a new RFC, and the ADR keeps its number as a record of what was built, or as a pointer to the RFC if nothing was. A rewritten ADR says which of its decisions still hold and which have since been reversed.

### Files, headers, and index

| | RFC | ADR |
| --- | --- | --- |
| File name | `{number}-{slug}.md` | `{number}-{slug}.md` |
| Header fields | Status, Author(s), Created, Last Updated | Status, Created, Last Updated |
| Sections | Abstract, then numbered sections from `1. Motivation` | Context, Decision, Consequences |

- Files that accompany an RFC, such as test scripts, their output, and images, go in a directory next to it, named after the RFC file without its extension.
- A new document takes the next number of its directory, padded like its neighbors. The RFC and ADR numbers are independent.
- A document is never renumbered or moved, because code comments, issues, and pages outside the repository cite its path.
- The title is `# RFC N: Title` or `# ADR-N: Title`. The header is a bulleted list directly under the title.
- A header adds link fields such as Tracking Issue, Related, Supersedes, Superseded by, Graduated into, or Graduated from where they apply.
- RFC statuses are Draft, Partially Implemented, Implemented, and Superseded. ADR statuses are Proposed, Accepted, Implemented, Documented existing implementation, and Superseded.
- An ADR may add Alternatives Considered and References.
- Every document has an entry in the index of its directory. An RFC entry starts with a status marker, which changes in the same pull request as the status.

### Tense

An ADR uses the present tense, because it records what is decided or built. In an RFC, the verb says what exists and what is proposed:

- What exists takes the present tense: "The query service reads `max_trace_size`."
- What the RFC proposes takes "will": "The query service will read `max_spans_per_trace`."
- A requirement that every implementation is held to, as in [RFC 0026](../rfc/0026-service-behavior-rules.md), takes "must" or "must not".
- A condition that the proposed system checks at run time takes a "when" or "while" clause that names what the system reads, followed by the "must" or "will" form: "While the store is unreachable, the ingester must not commit the offset."
- A rejected alternative takes "would".

A "will" sentence stays unchanged after its behavior is built. The milestone says what is built: "Implemented in PR 234: the query service will read `max_spans_per_trace`." A changed decision rewrites the sentence while the RFC is being implemented.

### Evidence for claims about other systems

A design often depends on how a database or another external system behaves. The author tests such a claim and records the test in the RFC, so that a reviewer checks that the test is adequate instead of repeating it or taking the claim on trust.

- **Run the test before stating the claim.** Documentation describes what a system is meant to do, and a test shows what the tested version does. Where the two differ, the RFC says so.
- **Script the test.** One script starts the environment from a clean state, runs every test, and prints each result under an identifier.
- **Commit the output.** It goes in the same directory and names the version of the system that was tested.
- **Cite the test from the claim.** An appendix of the RFC lists the tests with their results, and each claim in the body names the test that backs it.
- **List what was not tested.** A claim that rests on documentation alone, or that cannot be tested, appears in a "Not tested" list with the reason.
- **Review the test as evidence, not as product code.** The files are not built, shipped, or maintained after the RFC merges. A review checks that each test is adequate for its claim and that the committed output shows what the RFC says.

[RFC 0022](../rfc/0022-clickhouse-schema-migrations.md) is an example.

## Consequences

The rules are stated once, so a change to them is made in one place. A Jaeger UI contributor has to follow a link into the `jaeger` repository to read them.

A reader of an RFC can tell the proposed behavior from the existing behavior in each sentence. Because a "will" sentence stays after the behavior is built, the tense says what the RFC proposed and not what exists today, so a reader finds what is built in the milestones.

The documents that exist on the date of this ADR are not rewritten to follow it, so a reader cannot rely on tense in them.
