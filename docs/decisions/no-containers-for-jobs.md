# No containers for jobs

A job runs as a process of the user of the node, in a folder that stays there. Only its
[services](../configuration.md#services) are in containers.

- A Mac cannot run macOS tools in a container: no Xcode, no simulator, no Flutter for iOS. Those are the jobs that
  most need another computer.
- On a Mac, Docker works inside a virtual machine, with a part of the memory. Tests outside of it use the whole
  computer.
- The folder that stays is what makes the second run quick: dependencies and build caches are already there.
- An image for each project would be one more thing to write and to keep up to date.

The cost is clear: there are no walls. A job can do what the user can, as [the security model](../security-model.md)
says at its start, and it finds the tools that the node has. That is why a job declares them in `needs.tools`, and a
result says which versions it used.

Think again if people who do not trust each other have to share nodes. A container alone would not be enough for that.
