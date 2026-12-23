# Troubleshooting

Start with `stormo doctor`, on the computer with the problem. Each line is a check, with what solves it after the
arrow. It changes nothing. Its lines hold no token or secret, but they do have addresses, names and folders: look before
you publish them.

## A computer does not connect

`stormo doctor` names the cause in `client.` or `node.` lines. The usual ones:

| It says | Why | What to do |
|---|---|---|
| `no such host` | The name in the access string means nothing on this computer | Use a name that it can resolve, or an address: start the coordinator with another `--url`, then make a new string |
| `connection refused` | Nothing listens there | Is `stormo server` running, and with `--listen :7711`? Without it, it accepts only its own computer |
| `i/o timeout`, `no route to host` | The way is closed | Open port 7711 over TCP in the firewall of the coordinator's computer. Some guest and office networks keep computers apart |
| `the certificate is not the one of the known coordinator` | Another coordinator answers, or this one has a new data directory | If you know why, use a new access string. If not, find out who answers |
| `no user configuration`, `this access was revoked`, `this access has expired` | This computer has no valid access | Ask who runs the coordinator for a string, made with `stormo token create ben --role user`, then `stormo connect --replace -` |
| `different protocol` | Another version of Stormo | [The same version everywhere](operations.md#updating) |
| `this code is wrong, expired or already used` | The string for a node works once and for 15 minutes | `stormo node enroll n2 --replace`, and use the new one |

The address of the coordinator is written in the access string. If it changed, [write the new
one](operations.md#another-address) in the configuration of each client and node.

On macOS a program that starts as a service may need a permission to reach the local network, which one started in
Terminal does not ([Apple's
note](https://developer.apple.com/documentation/technotes/tn3179-understanding-local-network-privacy)). If the agent
connects from Terminal and not as a service, look in System Settings, Privacy & Security, Local Network. We have not
tried this case yet.

## A job waits

`stormo run` says why when the waiting begins, with a sentence for each node, such as `waiting, resources: n1: load 21.3
on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)`. `stormo status` shows the reason of this moment
for every job that waits.

A heavy job waits for a computer that is not busy. To change a limit, stop the agent of that node and start it with the
option that the message names: [all of them](operations.md#limits-of-a-node). How long a job waits is in [architecture](architecture.md#which-node).

## No node can run the job (exit code 3)

The message says what each node lacks:

| It says | What to do |
|---|---|
| `go missing` | Install it there. If it is there, the agent does not see it: its `PATH` can be another than yours, [above all as a service](operations.md#services). Tools are looked for at the start and once an hour |
| `go 1.23.4 found, 1.22 required` | Without `>=`, only versions that begin with 1.22 do. For later ones too, write `">=1.22"` |
| `secret NPM_TOKEN missing` | [Add it](configuration.md#secrets) on the node, mode 600 |
| `docker missing, required for services` | Install Docker with Compose there |

## The job works here and fails on the node

- A file is missing: git ignores it, or [the copy leaves it out](copy.md).
- A variable is missing: a job gets [few of them](configuration.md#a-job). Declare the others in `env`.
- An old folder is in the way: `stormo run test --fresh` starts from an empty one.
- The setup runs every time, with a warning: [the two setups](configuration.md#the-two-setups).

## The reports are refused

| It says | What to do |
|---|---|
| `no report matches` | The command wrote none, or elsewhere. Paths are from the root of the project, also with a `cwd` |
| `matches ..., a file of the project` | An old report is in the copy: delete it and add its folder to `.gitignore` |
| `no test executed` | All were skipped, or the command selected none |
| `exited with code 1: see the log` | The tests passed, but the runner did not end well: coverage, a handle left open, an error after the tests |

A test that failed and then passed is red: [why](configuration.md#suites).

## The result seems old

- An artifact can be of an earlier run if its folder is in `cache_dirs` and the job did not write it again. Delete it
  at the start of the command, or write artifacts outside of the caches.
- The job seems to run on an old version of a file: [files changed through a memory
  mapping](copy.md#files-changed-through-a-memory-mapping).
- `stormo results 12 --check` says whether a result is of the files that you have now.

## Containers stay behind

If Docker did not answer when a job ended, the result says which containers are left and the command that removes
them. The agent also removes those of its jobs that are over, every ten minutes.

## Report a problem

Open an issue with the output of `stormo version --json` and `stormo doctor` from each computer involved. A security
problem goes [somewhere else](../SECURITY.md#report-a-problem).
