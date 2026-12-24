# Share computers in an office

For who runs the coordinator. People share one queue. A **common** computer takes the jobs of everybody, a **reserved**
one only those of some people: your jobs run on your computer or a common one, never on the computer of somebody else.

| Computer | Its list | Whose jobs it runs |
|---|---|---|
| `pc-1`, a PC in the office | none | everybody's |
| `ana-mac`, the computer of Ana | `ana` | Ana's |
| `bob-pc`, the computer of Bob | `bob` | Bob's |

The list is on the computer, written by who uses it, and checked there and by the coordinator. Before you start, read
[what this does not protect from](#what-it-does-not-protect-from).

## Names

A person has a name, such as `ana`. The accesses `ana.mac`, `ana.agent` and `ana.2` are hers too: the name is what
stands before the first dot. A list with `ana` takes them all. A list with `ana.agent` takes that one only.

Give each person two accesses, `ana` for what she types and `ana.agent` for her AI agents, so that one can end without
the other. `local`, the administrator's, counts as one more person.

## First, your own computers

[Update](operations.md#updating) all computers to the same version: an earlier agent does not start with a list.

Reserve the computer of the coordinator, if it is a node, before anybody else gets an access: a job that runs there
has the data of the coordinator within reach, and who can read them can become its administrator. `stormo token create`
warns when it makes the first access of somebody else there, and so does the agent at its start.

Ana runs the coordinator. So far she has sent jobs as `local`. She makes an access of her own, keeps the
administrator's in another folder, and reserves the computer:

```sh
stormo token create ana --role user --out ana.access
STORMO_HOME=~/.stormo-admin stormo connect - < ~/.stormo/server/access
stormo connect --replace - < ana.access
stormo agent only ana
```

From now on, run the commands of an administrator with `STORMO_HOME=~/.stormo-admin` in front. `stormo agent only`
alone shows the list. A running agent reads a change by itself, the coordinator knows it within a minute, and until
then the node gets no job. A list that lets in somebody new, or `--common`, also drains the node: within a minute it
stops getting jobs. When `stormo status` says `draining`, an administrator runs `stormo node resume <name>`. Before that
the command changes nothing, and says `was not drained`.

Do the same on her other nodes, or join them with `--only ana`. A node without a list stays common. Make a new common
one with `stormo node enroll pc-2 --common --out pc-2.access`: with two people, `enroll` wants one of those two.

## The first day of a colleague

On your computer:

```sh
export STORMO_HOME=~/.stormo-admin
stormo token create bob --role user --expires 90d --out bob.access
stormo token create bob.agent --role user --expires 90d --out bob.agent.access
stormo node enroll bob-pc --only bob --out bob-pc.access
unset STORMO_HOME
```

Give Bob the three files in a private way; the string of the node works once, for 15 minutes. On Bob's computer, with
the same version [installed](install.md):

```sh
stormo connect - < bob.access
STORMO_HOME=~/.stormo-agent stormo connect - < bob.agent.access
stormo agent --join - < bob-pc.access
```

The agent says `this computer runs only the jobs of bob`. Stop it with Ctrl-C and run `stormo service install agent`.
The AI agent of Bob has to run with `STORMO_HOME` set to the full path of `.stormo-agent`. Delete the three files.
`stormo status` now says whose each computer is.

While the coordinator does not answer, `stormo run` runs the job on the computer that sends it. For who must not, AI
agents above all, add `fallback: never` to `config.yaml` in `.stormo` or `.stormo-agent`.

## Whose turn it is

A free computer takes a job of the person who was served least recently, and among those of that person, of the folder
served least recently; a job on a computer that takes only your own does not count against you. So give each AI agent a
[worktree](agents.md#many-agents-at-once) of its own: each folder has its turn, and a long queue of one agent does not
hold back the others.

## Renew an access

A name is never used twice. Make a new one of the same person, move to it, and end the old one when its jobs have
ended, because revoking cancels them. Lists with `ana` take `ana.2` too, and not `ana-2`, which is another person.

```sh
stormo token create ana.2 --role user --expires 90d --out ana.2.access   # as administrator
stormo connect --replace - < ana.2.access                                # where ana was used
stormo token revoke ana                                                  # as administrator
```

## Somebody leaves

As administrator, end each access of Bob (`stormo token list`) and take Bob's computer away:

```sh
stormo token revoke bob
stormo token revoke bob.agent
stormo node drain bob-pc
stormo node remove bob-pc
```

Bob's jobs could read what was on the common nodes. So, for each of them:

1. Change the [secrets](configuration.md#secrets) on it: new values at the service that gave them, then in the files.
2. Give it a new token: stop its agent, run `stormo node enroll pc-1 --replace --common --out pc-1.access` as
   administrator, and on the node `stormo agent --join - < pc-1.access`.

Then make a [new backup](operations.md#backup). In an old one the accesses of Bob are still valid.

## Update

The coordinator first, then each computer when its user likes, with `stormo service restart server|agent` after the new
program is in place: [updating](operations.md#updating).

## What it does not protect from

- **Who controls the coordinator can run code on every node**, the reserved ones too: it says who sent a job.
- **People on a common node are not separated.** A job there can read the code, secrets and results of the others.
- **A list looks at who sends a job, not at who wrote the code.** If Ana runs the tests of a branch of Bob's, Bob's code
  runs on Ana's computer.
- **Under WSL a job can reach the Windows disk**, and start Windows programs. To close both, write this in
  `/etc/wsl.conf`, then run `wsl --shutdown` in Windows:

  ```ini
  [automount]
  enabled = false
  [interop]
  enabled = false
  ```

  A job that can use Docker can still reach the disk. The rest is in the [security model](security-model.md).
