# Quick start

The commands of the [README](../README.md#quick-start) one by one, with a small project that needs only git and a
shell. [Install](install.md) the program first.

There are three parts, all in the same program:

- the **coordinator** (`stormo server`) keeps the queue, the results and the list of who may use it;
- a **node** (`stormo agent`) runs jobs; every computer that has to run them is one;
- the **client** (`stormo run` and the rest) is what you, or your AI agent, type in the folder of a project.

One computer can be all three.

## The first computer

### Start the coordinator

```console
$ stormo server
stormo: API token in /Users/ana/.stormo/server/api-token
stormo: access string of the administrator, for you only, in /Users/ana/.stormo/server/access: stormo connect - < /Users/ana/.stormo/server/access
stormo: the others get theirs from: stormo token create <name> --role user
stormo: certificate fingerprint sha256:238eb9bf433f7cb85a9d84e9d2f28067064d6a37b1f90beec5831c507ee32e7c
stormo: access strings give 127.0.0.1:7711, which works on this machine only: for other machines start the server with --listen (for example --listen :7711) and --url, the address they use
stormo: listening on https://127.0.0.1:7711
```

It stays in this terminal. Everything Stormo keeps is in `~/.stormo`, or in the folder that `STORMO_HOME` names.

### Connect as a client

In another terminal:

```console
$ stormo connect - < ~/.stormo/server/access
stormo: connected to https://127.0.0.1:7711, saved in /Users/ana/.stormo/config.yaml
```

This works because you run the coordinator: the string in its `access` file makes you its administrator. It is for you
alone. [Everybody else](#another-person-or-computer-that-sends-jobs) gets a string of their own.

### Add this computer as a node

```console
$ stormo node enroll n1 --out n1.access
stormo: access strings give 127.0.0.1:7711, which works on this machine only: for other machines start the server with --listen (for example --listen :7711) and --url, the address they use
stormo: n1 will take the jobs of everybody, unless its computer says otherwise: "stormo agent only NAMES" there
stormo: access string of n1 written to n1.access, valid for 15 minutes and once: on the new node, give it to "stormo agent --join -"
$ stormo agent --join - < n1.access
stormo: n1 has joined https://127.0.0.1:7711
stormo: agent started for https://127.0.0.1:7711
stormo: this computer runs the jobs of everybody
```

The node works while this command runs. `n1.access` is of no more use: delete it. The next time, start the node with
`stormo agent` alone.

A node takes no job with less than 10 GiB of free disk, and no heavy one, as a job is unless it says otherwise, while the
computer is busy. The job then waits, up to 30 minutes, and says which option of `stormo agent` [changes the
limit](operations.md#limits-of-a-node).

### Make a project

In a third terminal, make a folder with four files. `add.sh`, the program:

```sh
echo $(($1 + $2))
```

`test.sh`, its tests. They write a report in the JUnit format, as most test runners can:

```sh
mkdir -p reports
failed=0
check() { # name, expected, found
  echo "<testcase classname=\"add\" name=\"$1\" file=\"test.sh\">"
  [ "$2" = "$3" ] || { failed=1; echo "<failure message=\"expected $2, found $3\"/>"; }
  echo "</testcase>"
}
{
  echo "<testsuite>"
  check "adds zero" 2 "$(sh add.sh 2 0)"
  check "adds two numbers" 5 "$(sh add.sh 2 3)"
  echo "</testsuite>"
} > reports/junit.xml
exit $failed
```

`stormo.yaml`, what Stormo has to run:

```yaml stormo.yaml
version: 1
project: example
jobs:
  test:
    suite:
      type: junit
      run: sh test.sh
      reports: ["reports/*.xml"]
```

And `.gitignore`, because reports are not part of the project:

```
reports/
```

Then make it a git repository, with a commit that later runs are compared with:

```sh
git init
git add -A
git commit -m "Add numbers"
```

For a project of yours, `stormo init` proposes the `stormo.yaml`. [Configuration](configuration.md) has every key.

### Run the job

```console
$ stormo run test
stormo: uploading 4 files
stormo: job 1: test queued
job 1: succeeded: test, 100ms on n1
2 tests executed, 0 failed, 0 skipped; code 50417596a25e
details: /Users/ana/.stormo/runs/1/log
next: none
```

Now write a `-` in place of the `+` in `add.sh` and run it again, without a commit: the result is that of [the
README](../README.md#what-it-looks-like). In a terminal or from a script, the exit code tells the same: [what each one
means](json.md).

## The second computer

### Open the coordinator to the network

It listens only on its own computer until you say otherwise. Stop it with Ctrl-C and start it again:

```sh
stormo server --listen :7711 --url build.example.com:7711
```

- `--listen :7711` accepts connections from the network. They are always encrypted.
- `--url` is the name or address by which the other computers reach this one. It goes into the access strings, so it
  must work there: try `ping build.example.com` on the second computer. Without a name, use the address, such as
  `--url 192.0.2.10:7711`, and reserve that address in the router, so that it does not change. There can be [more than
  one](operations.md#another-address), with commas.
- If this computer has a firewall, let it accept connections to port 7711 over TCP. Nodes and clients open the
  connection to the coordinator, never the other way: only this computer needs an open port.

The node and the client of the first computer keep working. An access string made earlier has the old address.

### Join

[Install](install.md) the same version on the second computer. On the first:

```sh
stormo node enroll n2 --out n2.access
```

Bring `n2.access` there in a private way, such as `scp`: until it is used, whoever has it can join as `n2`. On the
second computer:

```sh
stormo agent --join - < n2.access
```

Back on the first, two nodes are ready:

```console
$ stormo status --brief
Stormo: 2 nodes ready, 0 running, 0 queued
```

If it does not join, it says why and tries again: see
[troubleshooting](troubleshooting.md#a-computer-does-not-connect).

A job goes to a node that has [what it needs](configuration.md#what-a-node-must-offer). To choose one yourself, use
`stormo run test --node n2`.

### From another network

To reach the coordinator from away, put the computers in one VPN, and give `--url` the address of the local network and
that which the coordinator's computer has in the VPN:

```sh
stormo server --listen :7711 --url 192.0.2.10:7711,198.51.100.10:7711
```

Do not open the port to the internet for this. One coordinator answers on all its addresses at once, always with the
same key, and clients and nodes [use the one that answers](operations.md#another-address). With `--listen
198.51.100.10:7711` instead, the coordinator does not start while
the VPN is off.

With some VPNs a computer does not reach its own address in the VPN. If the client or the node on the coordinator's
computer says `i/o timeout`, give those two the address `127.0.0.1:7711`.

## Another person, or computer, that sends jobs

A node only runs jobs. To send some, a computer needs an access. On the first computer, make one with the role `user`,
which runs jobs and cancels its own:

```sh
stormo token create ben --role user --out ben.access
```

Give `ben.access` to that person in a private way, and to nobody else: it holds a secret. On their computer, with the
same version of Stormo:

```sh
stormo connect - < ben.access
```

For the second computer of yours, do the same with a name such as `local.laptop`: what stands before the dot is the
person, here `local`. The other roles, and how to end an access, are in [operations](operations.md#accesses). Before you
let somebody in, read [the security model](security-model.md): who can send a job can do on your nodes what you can. To keep your computer for your own jobs while others share the
coordinator, see [share computers in an office](office.md).

## Start by itself

So far each part stops with its terminal. Stop them with Ctrl-C, then, on the first computer:

```sh
stormo service install server -- --listen :7711 --url build.example.com:7711
stormo service install agent
```

And on the second, once it has joined:

```sh
stormo service install agent
```

`stormo service status` tells whether they run and where their log is. More in [operations](operations.md#services).
