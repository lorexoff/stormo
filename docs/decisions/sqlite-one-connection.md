# SQLite with one connection

The coordinator keeps its state in one SQLite file and uses it through one connection.

- There is no database to install, and a backup is a file.
- One connection means one change at a time. Every change of a job is a transaction that reads and then writes, with
  nothing in between: two nodes cannot both get a job, and a result cannot arrive while the job is being cancelled.
- The writes are few: a heartbeat for each node every 15 seconds, and a handful for each job.

Each write waits until the disk has it, so that a power cut loses nothing that was confirmed. On a Mac that needs
`fullfsync`, a few milliseconds each time.

The contents of files are not in the database: they are files, named by their hash.

The cost: reads wait for writes, and there is one coordinator, not two that replace each other.

Think again if reading the state ever delays the heartbeats. The first step would be a second connection for reads.
