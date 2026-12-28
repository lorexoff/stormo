# Security model

**A job runs code with the rights of the user of the node.** Everything else on this page protects the way to that
point: who can send a job, who can read a result, and that nobody in between can.

## Who trusts whom

| | Trusts | Because |
|---|---|---|
| A node | the coordinator, and everybody with the role `user` or `admin` | they decide what runs on it |
| Who sends a job | the coordinator and the nodes | they get the code, and tell how the job ended |
| The coordinator | nodes, for the results of their own jobs only | a node could tell a false one |
| Everybody | the administrators | they decide who gets in |

So people who share a coordinator trust each other. For groups that do not, make separate coordinators with separate
nodes: there are no walls between projects, or between people whose jobs run on the same node.

A node can be [reserved to some people](office.md). The list is on the node, which checks it too, but who sent a job is
what the coordinator says: **who controls the coordinator can run code on every node.** The list looks at who sends a
job, not at who wrote the code. The node checks before it accepts a job, and joining again, a restart or a list that
cannot be read never open it.

## What a job can reach

What the user of the node can: their files, their keys, the local network, Docker if they can use it. That includes
the files of Stormo in `~/.stormo`: the token of the node, the secrets of every project and, if the computer is also a
client, its access. If that access is of an administrator, a job can use it to do all that an administrator can.

To narrow this:

- run the agent as a user of its own, with no other files and no access as a client;
- on a node that also sends jobs, use an access with the role `user`, not the administrator's;
- put on a node only the secrets that its jobs need;
- keep your own computer [for your own jobs](office.md), and let the others use the common nodes only;
- never leave common the computer of the coordinator: who can read its data can become its administrator;
- under WSL, [close the Windows disk](office.md#what-it-does-not-protect-from).

Processes that a job leaves behind are ended with it, unless they leave its process group on purpose.

## Docker

Services run in containers, the job itself does not: [why](decisions/no-containers-for-jobs.md). Stormo refuses a
services file that would [reach your own data or the network](configuration.md#services) by mistake. It is not a
defence against a bad intention: `privileged`, `devices`, `pid: host` and the like stay possible. Who can use Docker
can in practice do on that computer what root can, or on a Mac what Docker's virtual machine can: so can every job of
a node with Docker.

## Roles

| | `viewer` | `user` | `admin` |
|---|---|---|---|
| See nodes, jobs, logs, artifacts and metrics of everybody | yes | yes | yes |
| Send jobs | | yes | yes |
| Cancel jobs | | its own and those under its name | all |
| Add, drain and remove nodes, make and revoke accesses, read the audit log | | | yes |

The token of a node is none of these: with it one can only ask for jobs, get their code and deliver their results. It
does not open what clients use, and no access opens what nodes use.

The coordinator records a success only if the exit code and, for a suite, the numbers of its tests show it. This stops a
node with a defect, not a dishonest one, which can invent the numbers. That the [parts of a
suite](configuration.md#parts-of-a-suite) ran different tests also rests on what the nodes say. A node that ends its jobs early looks faster in
`stormo status`; that decides nothing.

Without a token one can ask whether the coordinator is alive (`/healthz`, `/readyz`) and try to join with a code.

## The network

- Every connection is TLS 1.3. There is no option to turn it off.
- Clients and nodes accept only the key whose fingerprint is in their access string, or, if the coordinator has a
  certificate of yours, one that the system trusts. Otherwise they send nothing.
- The coordinator listens on its own computer only, until you give `--listen`. The open port needs no other protection
  to keep strangers out, but do not put it on the internet without a reason: a VPN or a firewall costs little.
- Clients and nodes do not use the proxy of the system to reach the coordinator.
- A coordinator can have [several addresses](operations.md#another-address). An address only says where to try. A token,
  or the code of a join, leaves only after the other side has proved the key of the coordinator, or, with a certificate
  of yours, shown one valid for the name in `coordinator:`. A machine at another of those addresses sees a TLS greeting:
  without a name if there is a fingerprint, with the name of the coordinator otherwise.
- Who has a good access or node token is told the local IPv4 addresses and the `.local` name of the coordinator's
  computer. A client away from home tries those private addresses in the network where it is.
- A copy of the coordinator with the same key passes the check, so clients could reach either one. Turn the old one off
  before you start the copy.
- A request has limits: 16 KiB of headers, 30 s for a body to arrive, 60 s for a list of files, and a transfer that
  stands still for 60 s is cut, also an answer that nobody reads.
- With less than 2 GiB free on its disk the coordinator takes no code and no job, with less than 1 GiB no
  artifact, with less than 256 MiB no log. It always takes results.

## Tokens

- A token is 256 random bits. The coordinator keeps only its hash, except for `local`, which is in `api-token` in its
  data directory.
- An access string holds the token. Read it from a file with `-`, as in `stormo connect - < ana.access`: other users
  of the computer can see the arguments of a command.
- The string in the `access` file of the coordinator is the administrator's: give it to nobody. Others get
  [one of their own](operations.md#accesses).
- Keep files with an access string out of the folders of projects. Stormo refuses to copy those ending in `.access`; one
  with another name would go with the code.
- The string for a node holds a code instead, good once and for 15 minutes. The node makes its token itself.
- Files with a token, key or secret have mode 600, their folders 700, and Stormo refuses to read one that others can.
- Revoking an access ends its open requests and cancels its unfinished jobs. An access that expires does not stop the
  jobs already sent.
- Who can read the state sees the list of each node, also which of its names have no valid access.
- After a restore, an access that was revoked after the copy [is valid
  again](operations.md#restore).

## Secrets

[Secrets](configuration.md#secrets) stay in a file on the node. The coordinator knows their names, not their values.
In logs, reports and results, Stormo replaces with `***`:

- the values of the secrets that the job asked for;
- its own tokens and key on that computer;
- each of them also as written in a URL, in JSON, in XML and, whole, in Base64.

Not hidden:

- other encodings, a part of a value, or a value inside a longer text in Base64;
- a value that a job printed with colour codes inside it: the end of the log in a result drops the codes and shows it
  whole;
- the secrets of other projects, if a job reads their file and prints them;
- anything in an artifact: files are delivered as they are;
- the token and key of a coordinator on the same computer that uses another `--data` or `--tls-key`.

This is a help against accidents. Code that wants to send a secret out can.

## What stays, and where

| Where | What | For how long |
|---|---|---|
| Client | logs and artifacts of its runs, in `~/.stormo/runs` | 30 days |
| Coordinator | code, logs, artifacts, history, audit log | [see operations](operations.md#what-is-deleted) |
| Node | the last copy of each project for each person, with its caches, in `~/.stormo/agent/work` | until no job has used it for 30 days, or [sooner if the disk is short](operations.md#nodes) |

None of this is encrypted by Stormo. If the disk can be stolen, encrypt the disk.

The audit log has who did what and when: it never has tokens, secrets or text from the tests.

## Commands that jobs ask for

For a command in `needs.tools`, the coordinator asks a node only about jobs of people it works for. The node only looks
for the name in its `PATH`: it never runs it, and a path or an option is refused. `stormo status` does not tell the
answers. Who may use a node can learn which commands it has.

## Git in the copy

The job gets a git repository made from the copy. Nothing of your own `.git` is sent, but the hash of your commit. Stormo
runs no git on a node, and makes `.git` again for each job: a hook or a setting that a job writes there does not reach the
next one.

The node keeps the contents of earlier copies in the folder of the project. So a file that you deleted stays readable,
to later jobs of that folder too, until that store starts again, the folder is emptied or a job runs with `--fresh`.

## Text from the nodes

What a node says about itself is cut and made one line by the coordinator, and again by the command line: it cannot
write in your terminal. A node with a list that is not valid gets no job.

## Text from the tests

What a test prints can be written to deceive an AI agent. Results show it, the end of the log too, under a line that
calls it data, without control characters. A `hint:` is a fixed sentence of Stormo, with nothing from the log. The last line, `next:`, is always by Stormo; a name in its command is quoted for the shell.

## The releases

Each release has checksums and a signed tag, and one made by the release workflow also has an attestation of where it
was built; 0.2.0 and 0.3.0 have none. From 0.3.0 the checksums are signed too, after the attestation, if there is one, was
checked. See [how to check
them](install.md) and [how a release is made](decisions/release.md).

[`stormo update`](operations.md#updating) takes only what one of the two keys inside the running program signed, so a
false release needs both GitHub and the maintainer's key. It never goes back to an older version unless a person names
it. `ssh-keygen -Y verify` accepts a signature of the everyday key made without a touch; `stormo update` does not.

| Who controls | Gets |
|---|---|
| The network | Only an update that fails |
| The maintainer's GitHub account, not a key | Can hide a new release, or call an old one the latest: the program does not go back by itself. Cannot make a program that `stormo update` takes. Can deceive who installs by hand and does not check the signature |
| The maintainer's computer | Cannot copy the key out of its chip. Can ask for a touch, or swap a file while a real release is signed |
| The spare key and its passphrase | Can sign; still needs GitHub to publish |

A signature has no date that expires, so an update that is held back is not noticed. A job can already replace the program
of its node, as the user of the node: `stormo update` gives it nothing new. The same job can write the files in
`~/.stormo/run` and `~/.stormo/agent/hold`: a false one can make an update stop jobs or judge wrongly how it went, or
keep the node from taking jobs. It never decides which program is run. The coordinator tells its version only to who
shows an accepted token. No computer updates another one.
