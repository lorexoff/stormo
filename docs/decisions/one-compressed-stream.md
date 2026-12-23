# One compressed stream

Files travel by content. The receiver says which hashes it lacks, and gets them all in one gzip stream: for each
content its hash, its length and its bytes.

- One request for each file would wait for the network thousands of times on the first copy of a project.
- Each content is checked and saved as it arrives, so after an interruption only the rest is sent again.
- What has not changed is never sent, whatever its name: a renamed file costs nothing.
- gzip at its fastest level is in the standard library of Go. zstd is better, but one more dependency.

A stream has at most 10,000 contents and 4 GiB; a larger copy takes several.

The cost: a changed file is sent whole, also if one line changed.

Think again if projects with large files that change often become common.
