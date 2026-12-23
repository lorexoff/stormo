# Go

Stormo is one Go program without cgo.

- One file to copy on each computer, with nothing to install beside it, for macOS and Linux on two processors, built
  from any of them.
- What it does most is wait: for processes, for files, for the network. Go's standard library has the TLS, the HTTP
  and the processes it needs. There are four direct dependencies.
- The heaviest thing it computes is SHA-256, for which Go uses the instructions of the processor.

The cost is a binary larger than one in C or Rust, and some memory for the garbage collector.

Think again if a measured limit turns out to be of the language.
