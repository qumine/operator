# Reporting a security concern

[Report a vulnerability privately on GitHub](https://github.com/qumine/operator/security/advisories/new). You can also choose **Report a vulnerability** on the repository’s **Security** tab. Keep sensitive details out of public issues and pull requests.

## What to include

- The Operator version or commit, Kubernetes version, replica count and whether Gateway integration is enabled, plus the Helm chart version or the revision of the Kustomize manifests.
- What you expected, what happened and what it affects, such as namespace isolation, world integrity, backup access or management permissions.
- A minimal example with made-up data, such as server `demo`, class `local` and hostname `demo.example.invalid`. If a world is needed, use a new one in a disposable namespace.
- Only the relevant resource fields, status phases and condition reasons. For backup or restore reports, include the storage location settings that matter. For management permissions, describe the relevant role bindings and proxy settings.

Remove cluster credentials, service account tokens, private keys, image pull Secrets, signed object URLs, user data and world archives before sharing. If a credential has already been disclosed, revoke it through its issuer and tell the maintainer what was affected without sending the credential.

## Coordinating a fix

Maintainers can use a private advisory to track the affected versions, coordinate a fix and agree on disclosure. The changelog names the fixed release and any upgrade steps once disclosure is appropriate.
