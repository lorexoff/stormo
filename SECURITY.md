# Security

**A job runs code with the rights of the user of the node.** There is no sandbox. Who may send a job to a node can
read and change there whatever its user can. This is how Stormo is meant to work, not a flaw: use it with people you
trust, and give those who do not trust each other separate coordinators and nodes.

[The security model](docs/security-model.md) says who can do what, what is protected and what is not.

## Report a problem

In private, never in an issue: <https://github.com/lorexoff/stormo/security/advisories/new>.

Say what an attacker needs to have, what they get, and how to repeat it. Take tokens, access strings and secrets out
of what you send. The answer comes there too; no time is promised.

These are problems we want to know about:

- something that a person without an access, or with a lower [role](docs/security-model.md#roles), can do and should
  not;
- a node that gets code of jobs that are not its own, or a client that trusts another coordinator than its own;
- a secret in a log or a result, in one of the forms that [are hidden](docs/security-model.md#secrets);
- a file written outside of its folder, on any of the computers, by a name in a project, a report or an artifact;
- a success for a job whose tests failed or did not run.

## Versions

Fixes go into the last released version only.
