# How to Contribute to Jaeger

We'd love your help!

Jaeger is [Apache 2.0 licensed](./LICENSE) and accepts contributions via GitHub
pull requests. This document outlines some of the conventions on development
workflow, commit message formatting, contact points and other resources to make
it easier to get your contribution accepted.

We gratefully welcome improvements to documentation as well as to code.

Table of Contents:

* [Making a Change](#making-a-change)
* [AI Usage Policy](#ai-usage-policy)
* [Pull Request Limits for New Contributors](#pull-request-limits-for-new-contributors)
* [Enforcement](#enforcement)
* [License](#license)
* [Certificate of Origin - Sign your work](#certificate-of-origin---sign-your-work)
* [Branches](#branches)

## Making a Change

### Open an issue first

**Before making a change, please open an issue**, unless one already exists. Each issue
should describe the following:

* Requirement - what kind of business use case are you trying to solve?
* Problem - what in Jaeger blocks you from solving the requirement?
* Proposal - what changes do you propose to solve the problem or improve the existing situation?
* Any open questions to address

Discussing your proposed changes ahead of time will make the contribution
process smooth for everyone. A maintainer who agrees with the approach and is
willing to accept a contribution applies the `help wanted` label to the issue.
Once the issue carries that label, make your changes and open a pull request (PR).

### Bug reports

A bug report costs a maintainer the time to read it, to reproduce it and to
decide whether the project wants it fixed. Reproducing a bug does not make it
worth this time. A tool that looks for bugs finds many that no user of Jaeger
runs into, and it finds them in minutes. A bug report must therefore follow
these rules, whether or not AI was used to find the bug or to write the report:

* A bug report must state how the bug was found: while using Jaeger in
  production, while using Jaeger in a test or demo setup, or while looking for
  bugs. Looking for bugs includes reading the code, scanning it with a tool,
  fuzzing, and probing a running Jaeger. Reproducing such a bug in a running
  Jaeger does not change how it was found.
* A bug report must say why the bug matters: what a user of Jaeger does to run
  into it, and what the user loses when it happens. Maintainers may close a
  report of a bug that was found by looking for bugs and that no user is likely
  to run into, even when the bug is real.
* The person who files a bug report must personally check that each finding of
  a scanner or an AI agent is real and that a user can run into it, before
  filing it.
* The findings of one scan or of one run of an agent must be reported in a
  single issue, and not in one issue per finding. A maintainer decides which of
  them the project wants fixed and opens an issue for each.
* A security vulnerability must be reported as
  [Reporting a Vulnerability](./SECURITY.md#reporting-a-vulnerability) says, and
  not in a bug report.

[Enforcement](#enforcement) says what maintainers do with a bug report that
breaks these rules.

### Assigning Issues

We do not assign issues to contributors. It is almost never the case that multiple
people jump on the same issue, and practice showed that occasionally people who ask
for an issue to be assigned to them later have a change in priorities and are unable
to find time to finish it, which leaves the issue in limbo.
So if you have a desire to work on an issue, feel free to mention it in the
comment, then link the pull request to the issue as described in
[Link each pull request to an issue](#link-each-pull-request-to-an-issue).

### Link each pull request to an issue

Every pull request must be linked to the issue it addresses. Use a GitHub closing
keyword in the PR description, for example `Fixes #123`, or explicitly link the
issue in GitHub's sidebar, so GitHub records the canonical issue relationship. A
bare issue number in a title, commit, or comment is not sufficient. A closing
keyword that appears only in a commit message does not link the open PR to the
issue for this policy.

The linked issue must be open and carry the `help wanted` label, which a
maintainer applies when the project is ready to accept a contribution for that
issue. An issue in another repository of the `jaegertracing` organization
qualifies. If the issue you want to work on does not carry the label, ask on the
issue before writing code, because the maintainers may not want the change or
may already be working on it.

A pull request that is not linked to such an issue receives a comment that
points to this section. It is labelled `unapproved-issue` when it is linked to
an open issue of the `jaegertracing` organization that does not carry
`help wanted`, and `missing-issue` otherwise.
Adding a closing keyword for a qualifying issue to the description removes
the `missing-issue` or `unapproved-issue` label.
The pull request is checked again when its description is edited, and once a
day while it carries one of the two labels. Edit the description after you link
an issue through the sidebar to have it checked sooner. A pull request gets the
`stale` label when it has had no activity by a person for 14 days, its `waiting-for-author`
label has been set for 14 days, and its author still owes an issue, a reply or a push. The author
owes an issue only while no maintainer has taken part in the pull request. A pull request that stays `stale` with no activity by a person for 7 more days is
closed automatically. Activity by a person, such as a comment, a review or a push, starts both
counts again. A closed pull request
can be reopened once its description links a qualifying issue. Pull requests from maintainers and from
Dependabot and Renovate are exempt, and a maintainer may exempt any other pull request,
such as a fix for a typo, by applying the `no-issue-needed` label to it. A
maintainer may also keep a flagged pull request open with the `do-not-expire`
label.

Only one active PR may normally be linked to an issue. Drafts and maintainer PRs
count. If another active PR is already linked, coordinate with its author and
maintainers instead of starting duplicate work. The repository may label a
duplicate PR and point to the primary PR; this does not close the PR. For umbrella
issues or intentionally competing implementations, a maintainer may apply the
`allow-multiple-prs` label to the issue.

### Creating a pull request

If you are new to GitHub's contribution workflow, we recommend the following setup:
  * Go to the respective Jaeger repo on GitHub and create a fork using the button at the top. Select a destination org where you have write permissions (usually it is your personal "org").
  * Clone the fork into your workspace.
  * (Recommended): register upstream repo as remote
    * After you clone your forked repo, running below command
      ```bash
      git remote -v
      ```
      will show `origin`, e.g. `origin git@github.com:{username}/jaeger.git`
    * Add `upstream` remote:
      ```bash
      git remote add upstream git@github.com:jaegertracing/jaeger.git
      ```
    * Fetch it:
      ```bash
      git fetch upstream main
      ```
    * Repoint your main branch:
      ```bash
      git branch --set-upstream-to=upstream/main main
      ```
    * With this setup, you will not need to keep your main branch in the fork in sync with the upstream repo.

Once you're ready to make changes:
  * Create a new local branch (DO NOT make changes to `main`, it will cause CI errors).
  * Commit your changes, making sure **each commit is signed** ([see below](#certificate-of-origin---sign-your-work)):
    ```bash
    git commit -s -m "Your commit message"
    ```
  * You do not need to squash the commits, it will happen once the PR is merged into the official repo (but each individual commit must be signed).
  * When satisfied, push the changes. Git will likely ask for upstream destination, so you push commits like this:
    ```bash
    git push --set-upstream origin {branch-name}
    ```
  * After you push, look for the output, it usually contains a URL to create a pull request.
  * After raising a PR, please refrain from repeatedly merging the upstream main branch into your feature branch unless you're specifically resolving merge conflicts or updating for critical changes. Each merge triggers a reset of CI checks, requiring maintainers to re-approve your PR, which adds unnecessary overhead.

Each PR should have:

* A descriptive title, known as ["commit message"][good-commit-msg]. In summary:
  * Limit the title to 50 characters
  * Capitalize the title
  * Do not end the title with a period
  * Use the imperative mood in the title
* A description of the problem it is solving, including the required canonical link to the corresponding issue, e.g. `Resolves #123`.
* A summary of changes made to solve the problem. Explain _what_ and _why_ instead of _how_.

## AI Usage Policy

The use of AI tools when contributing to Jaeger is governed by a separate document, [AI_POLICY.md](./AI_POLICY.md). Read it before submitting AI-assisted work.

## Pull Request Limits for New Contributors

To ensure high-quality code reviews and long-term codebase stability, we limit the number of simultaneous open PRs for new contributors.

### The Policy

Your limit of **simultaneous open PRs** is based on your history with this project:

| Merged PRs in this project | Max Simultaneous Open PRs |
| :--- | :--- |
| **0** (First-time contributor) | **1** |
| **1** merged PR | **2** |
| **2** merged PRs | **3** |
| **3+** merged PRs | **Unlimited** |

### Why We Do This

AI tools have dramatically reduced the cost of creating pull requests, but the burden on maintainers for reviewing them remains the same. Large-scale or complex refactors require significant effort to review, and a high volume of PRs from new contributors often leads to:

* **Review Bottlenecks:** Quality reviews take time. A flood of PRs prevents us from giving any single PR the attention it deserves.
* **Context Fragmentation:** Refactoring legacy code requires deep understanding. We prefer to work with you on one area of the code at a time to ensure the architectural direction is correct.
* **Reduced Noise:** This policy helps us distinguish between intentional improvements and automated "bulk" refactors that may introduce subtle regressions.

### How to Proceed

If you reach your limit, please focus on addressing feedback and merging your existing PR(s) before opening new ones. PRs opened in excess of these limits may be labeled as **on-hold** or closed to keep our backlog manageable.

### Tips for Success

* **Verify AI Output:** If you use AI tools to assist in refactoring, you are responsible for manually verifying every line. We expect contributors to be able to explain the "why" behind every change.
* **Small over Large:** Smaller, atomic PRs are much more likely to be merged quickly than large refactors.

## Enforcement

If an issue or a pull request does not meet these guidelines, maintainers may
close it without review. If a user repeatedly violates these guidelines, we may
ban that user from the `jaegertracing` organization.

## License

By contributing your code, you agree to license your contribution under the
terms of the [Apache License](./LICENSE).

### Copyright Header

If you are adding a new file it should have a header like below. In some
languages, e.g. Python, you may need to change the comments to start with `#`.
The easiest way is to copy the header from one of the existing source files and
make sure the year is current and the copyright says "The Jaeger Authors".

```
// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0
```

**Never remove existing copyright headers**.

Some files may have other copyright headers, such as:
```
// Copyright (c) 2017 Uber Technologies, Inc.
```

If you are modifying such a file you may add Jaeger copyright on top:
```
// Copyright (c) 2026 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
```

## Certificate of Origin - Sign your work

By contributing to this project you agree to the
[Developer Certificate of Origin](https://developercertificate.org/) (or simply
[DCO](./DCO)). This document was created by the Linux Kernel community and is a
simple statement that you, as a contributor, have the legal right to make the
contribution.

The sign-off is a simple line at the end of the explanation for the patch, which
certifies that you wrote it or otherwise have the right to pass it on as an
open-source patch. The rules are pretty simple: if you can certify the
conditions in the [DCO](./DCO), then just add a line to every git commit
message:

    Signed-off-by: Bender Bending Rodriguez <bender.is.great@gmail.com>

using your real name (sorry, no pseudonyms or anonymous contributions.) You can
add the sign off when creating the git commit via `git commit -s`.

### Missing sign-offs

Note that **every commit in the pull request must be signed**. Jaeger
repositories are configured with a [DCO-bot][dco-bot] that will check sign-offs
on every commit and block the PR from being merged if some commits are missing
sign-offs. If you only have one commit or the latest commit in the PR is missing
a sign-off, the simplest way to fix this is to run:

```
git commit --amend -s
```

which will prompt you to edit the commit message while adding a signature.
Simply accept the text as is, and push the branch:

```
git push --force
```

If some commit in the middle of your commit history is missing the sign-off, the
simplest solution is to squash the commits into one and sign it. For example,
suppose that your branch history looks like this:

```
fe43631 - Fix HotROD Docker command
933efb3 - Add files for ingester
214c133 - Rename gas to gosec
0a40309 - Update Makefile build_ui target to lerna structure
7919cd9 - Add support for Cassandra reconnect interval
a0dc40e - Fix deploy step
77a0573 - (tag: v1.6.0) Prepare release 1.6.0
```

Let's assume that the first commit `77a0573` was the commit before you started
work on your PR, and commits from `a0dc40e` to `fe43631` are your changes that
you want to squash. You can run the soft reset command:

```
git reset --soft 77a0573
```

It will undo all changes after commit `77a0573` and stage them. You can commit
them all at once while adding the signature:

```
git commit -s -m 'your commit message, e.g. the PR title'
```

Then push the branch:

```
git push --force
```

[good-commit-msg]: https://chris.beams.io/posts/git-commit/
[dco-bot]: https://github.com/probot/dco#how-it-works

## Branches

Before submitting a PR make sure to create a named branch in your forked repository. Our CI will fail if you submit a PR from the `main` branch. If that happens, just create a new branch and re-submit the PR from that branch.
