# Reports, one per runner

The comment at the top of each file says which runner and version wrote it. Paths and host names were replaced, and
where the comment says so lines of the runner inside a stack were cut.

The files named after a runner each hold one test that passes, one that fails and one that is skipped. The others
hold what that does not show: `pytest-collection`, `node-control` and `node-root-hook`.

`surefire.xml` alone was written by hand, after the format the tool is known to write: it has not been captured from a
real run.
