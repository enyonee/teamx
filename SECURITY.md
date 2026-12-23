# Security policy

## Report a vulnerability

Please do not describe a vulnerability in a public issue. Use GitHub's private reporting:
[open a private report](https://github.com/enyonee/teamx/security/advisories/new). If GitHub does not
offer you the form, open an issue that only asks for a private contact, without any details.

Say which version you run (`teamx version`), what an attacker needs, what they get, and how to
reproduce it. Leave out real tokens and your team's data.

Fixes go into the latest release; older releases are not patched.

## What is known and by design

The API has no authentication and no authorization, and text written by teammates reaches your agent's
context. Both are described in [Security and privacy](docs/privacy.md). Run the server only on a private
network, for people you trust.

These are worth a report:

- a secret that the scrubbing should catch and does not;
- a private session, repository or directory whose content reaches the server;
- a teammate's text that leaves the teamx data block or avoids the command warning;
- an update or an installer that accepts a file which does not match its checksum;
- code execution or database access through the API beyond what it offers.
