# Contributing to QuMine Operator

QuMine Operator manages persistent Minecraft worlds on Kubernetes. Changes should preserve existing worlds and keep standalone installations working without QuMine Gateway.

## Choose a starting point

For help with your cluster or a world, ask in the [QuMine Discord support forum](https://discord.gg/BaHJGws575).

- [Report a bug](https://github.com/qumine/operator/issues/new?template=bug.yml) with a minimal, reproducible example.
- [Suggest a feature](https://github.com/qumine/operator/issues/new?template=feature.yml) by describing the task you want to accomplish.
- [Report a documentation problem](https://github.com/qumine/operator/issues/new?template=documentation.yml) with the page, section and confusing step.
- [Report a security concern privately](SECURITY.md).

Open an issue to discuss compatibility before you code an API, storage format or deployment change. Small corrections can go straight into a pull request.

## Set up a checkout

You need Go 1.27.5 or later, golangci-lint 2.16.0, Make, Helm 3.8+ and kubectl, plus Docker for image builds. Run all commands from the repository root.

```sh
git clone https://github.com/qumine/operator.git
cd operator
git switch -c my-change
go mod download
```

See [API ownership](api/contracts.md) before changing runtime or gateway contracts. For storage changes, read the [storage transactions](docs/maintainers/transactions.md), [object store implementation and tests](docs/maintainers/object-store.md) and [CSI test guide](docs/csi-test.md).

## Test your changes

### Which tests should stay?

Show how you verified the change. A reproduction command, a before-and-after observation or a temporary test can be enough for a narrow fix. Keep a permanent case when it catches a realistic failure the existing checks miss and the impact would justify fixing it promptly.

Keep regressions for durable world data, backup and restore ordering, access decisions, and sleep and wake transitions. Drive reconciliation with `optest` when possible. Use envtest when the API server, watches, admission or field ownership could change the outcome.

Extend an existing case at the simplest layer that exposes the failure. Before removing a test, identify where each important outcome is still checked. Use a completion signal or a controlled clock for asynchronous work.

### Running checks

Run a focused test for one behavior.

```sh
go test -race ./server -run TestProvisioningEndsAtTheServerContainer
```

For a change to server provisioning, start with these packages.

```sh
go test ./server ./resolve ./workload
```

Format changed Go files with `golangci-lint fmt` and run the checks relevant to your change. CI runs the full suite. To run all of it locally, use these commands.

```sh
go mod tidy -diff
go mod verify
hack/contracts.sh pinned
make lint verify operator-build chart bundle
make test
```

`make test` covers the API server, standalone and integration scenarios. It downloads isolated API server and etcd binaries for Kubernetes 1.37 and installs the CRDs and backup admission policy into a real API server.

A bare `go test ./...` skips envtest without `KUBEBUILDER_ASSETS`. Pass `-count=1` when you run `./api/test` or `./scenario/...` by hand, because Go's test cache does not notice a changed CRD or Kubernetes version and can report an old pass.

For a schema change, also run `make test-1.35` and `make test-1.36`. CI runs the full race suite on 1.37 and repeats the API server tests on 1.35 and 1.36 without the race detector. See [CI and merge queue](docs/ci.md) for the required checks and cache behavior.

`make chart` renders the chart for Kubernetes 1.35, 1.36 and 1.37 and checks that Helm rejects 1.34. Use `--kube-version 1.35.0` for a manual offline render if your Helm client defaults to an older version.

Regenerate CRDs, DeepCopy methods and RBAC from their Go declarations with `make generate manifests`, and include the reviewed output in the same pull request. `make verify` checks for drift.

### Integration checks

- For catalog selection and rollback protection, run `go test ./resolve -run TestMinecraftWorldUpgrades -v`.
- To run [the S3 integration test](objectstore/store_test.go), set `QUMINE_S3_TEST_ENDPOINT` to a disposable S3-compatible store and run `go test ./objectstore -run TestMinIO -count=1`. The test writes to the `qumine-test` bucket.
- For changes that span Operator, Gateway and Server, run the [end-to-end test](docs/e2e-test.md). It creates and deletes its own kind cluster.
- For VolumeSnapshot backups, follow the [CSI test guide](docs/csi-test.md). The script changes cluster-wide resources.

## Local images

Build the controller image with Docker. For Helm, choose a local test cluster and check its context with `kubectl config current-context`.

```sh
make operator-image
```

The build creates `qumine/operator:dev`. With kind, use `kind load docker-image qumine/operator:dev`. With minikube, use `minikube image load qumine/operator:dev`.

Install the controller and its resource definitions from the local chart.

```sh
helm upgrade --install manager charts/operator \
  -n qumine-system --create-namespace \
  --set image.repository=qumine/operator \
  --set image.tag=dev --wait
```

Continue with the [quickstart](docs/quickstart.md#2-choose-the-server-images) to run a server using the published QuMine Server catalog. To test your own runtime images, build a local catalog below.

For development with Kustomize, `make operator-deploy` installs the CRDs, policy, roles and Deployment into the current cluster. To run the controller from your terminal instead, use `make operator-run` on a test cluster with the CRDs installed and no other controller running. It uses your current kubeconfig without leader election.

### Local runtime catalog

Clone [QuMine Server](https://github.com/qumine/server) alongside this checkout as `../server`. Set `REGISTRY` to a development registry your cluster can pull from. This command builds and pushes an image, then writes a digest-pinned catalog.

```sh
REGISTRY=registry.example.com/qumine
target=$(grep -m 1 '^paper:' ../server/catalog/release.txt)
go -C ../server run ./cmd/catalog build \
  --registry "$REGISTRY" --name default \
  --out "$PWD/bin/catalog.yaml" "${target:?Missing Paper target}"
kubectl apply --server-side -f bin/catalog.yaml
```

[Create a server class](docs/quickstart.md#create-a-server-class) and start a world using your catalog.

## Documentation

Edit user guides in `docs/`. The [GitHub Pages build](site/README.md) reads them directly. Keep the two READMEs as entry points to the guides. To test a documentation change with Node.js 26, run `cd site && npm ci --ignore-scripts && npm run build`.

## Commits and pull request titles

Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) for **every commit in a pull request** and for the **PR title**: a lowercase type, an optional scope in parentheses and a short description. For example, a PR titled `fix(operator): wait for backups before starting a server` might contain these commits.

- `fix(server): wait for the backup job to release the volume`
- `docs(lifecycle): explain the volume wait`

Use `!` before the colon for a breaking change, such as `feat(api)!: remove the deprecated server field`. Explain the impact and migration in the PR.

Prefer small commits that each build, pass their relevant tests and can be reverted independently. Keep a fix with its regression test and generated files with their source change.

Operator uses squash merges only. The PR title becomes the default commit subject on `main`, so describe the overall result and check it again before merging.

### DCO sign-off

Read the [Developer Certificate of Origin](https://developercertificate.org/) (DCO). By signing off, you certify that you have the right to submit the contribution under the project's license. Sign off each commit you author, even when the PR will be squash-merged.

```sh
git commit -s -m "docs(lifecycle): explain the volume wait"
git log -1 --format=%B
```

Check that the `Signed-off-by` trailer matches your commit author name and email. Both appear in the public history. Lowercase `-s` adds the trailer from your Git committer identity. Uppercase `-S` creates a cryptographic signature, which does not replace the trailer. Use `git commit -sS` for both.

If you forgot the trailer on your own latest commit, use `git commit --amend --no-edit --signoff` before pushing. If the commit is already public, coordinate with collaborators before rewriting a shared branch. Never sign off for someone else.

## Open a pull request

Keep one behavior change per pull request. Link any related issue, explain the user-visible result and include your verification steps. For storage or upgrade changes, explain recovery, existing volumes and older clients, and cover standalone operation.

Update [the reference](docs/reference.md) and [chart guide](docs/helm.md) when they apply. Add a short entry under [Unreleased](CHANGELOG.md#unreleased) for user-facing changes. Keep examples free of private data.

Dependabot updates dependencies in separate pull requests. Maintainers follow the [release steps](docs/maintainers/publishing.md).
