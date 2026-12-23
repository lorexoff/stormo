# Leases, and a node that disappears

A node that is silent may be dead, asleep or only cut off, and nobody can tell from outside. If the coordinator gave
up at once, a short fault of the network would throw away an hour of work. If it waited for ever, a dead node would
keep the job.

So each attempt has a lease, a random name with an end:

- the node confirms that it starts within 30 seconds, or the job goes to another;
- it sends a heartbeat every 15 seconds, and each one renews the lease for 45;
- without a heartbeat for 45 seconds the attempt becomes **suspect**: the job can go to another node, but the first
  one is not thrown away yet;
- if the first comes back before another has started, it goes on as if nothing had happened, or delivers the result it
  has ready;
- as soon as another starts, the first has lost: it is told to stop and what it sends is refused.

During a fault of the network the job can therefore run on two nodes for a while, but it has one result: a result
counts only with a valid lease, checked in the same transaction that records it.

With `retry: never` the job is not given to anybody else after it has started. The node has 10 minutes to come back,
then the job ends as a failure of the machines. This is for jobs that must not run twice, such as one that sends
something out.

If the coordinator itself was asleep or off, the silence says nothing about the nodes: all leases start again from
that moment. And every attempt has a last limit, the timeout of the job plus 15 minutes to deliver.

The cost: when a node really dies, 45 seconds pass before its job starts elsewhere.
