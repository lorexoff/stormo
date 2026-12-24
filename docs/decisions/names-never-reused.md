# Names are never used twice

The name of an access, once given, is never given again, not even after it is revoked.

Jobs and the audit log go by that name. If `ana` were revoked and the name given to somebody else, the new person
could cancel the jobs of the first, and the log would say that `ana` did what two people did.

The cost: to change the token of an access one needs a new name, such as `ana.2`: what stands before the first dot is
the person, so it is still Ana's. `stormo token list` keeps the revoked ones, at the end.

Names of nodes are different: a node is a place, not a person. `stormo node enroll n1 --replace` lets another computer
take the name `n1` and gives it a new token, and the old computer's token stops working.
