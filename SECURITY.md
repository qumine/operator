# Reporting a security concern

[Report a vulnerability privately on GitHub](https://github.com/qumine/operator/security/advisories/new). You can also choose **Report a vulnerability** on the repository’s **Security** tab. Keep sensitive details out of public issues and pull requests.

## What to include

- The Operator version or commit, Kubernetes version, replica count and whether Gateway integration is enabled. Include the Helm chart version or the revision of the Kustomize manifests.
- What you expected, what happened and the impact, such as a change to namespace isolation, world integrity, backup access or management permissions.
- A minimal example using synthetic data. If a world is needed, use a new one in a disposable namespace. Example names include server `demo`, class `local` and hostname `demo.example.invalid`.
- Only the relevant resource fields, status phases and condition reasons. For backup or restore reports, include the storage location settings that matter. For management permissions, describe the relevant role bindings and proxy settings.

Remove cluster credentials, service account tokens, private keys, image pull Secrets, signed object URLs, user data and world archives before sharing. If a credential has already been disclosed, revoke it through its issuer and tell the maintainer what was affected without sending the credential.

## Coordinating a fix

Maintainers can use a private advisory to track the affected versions, coordinate a fix and agree on disclosure. Reference the fixed release and any upgrade steps in the changelog once disclosure is appropriate.
