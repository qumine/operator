<p align="center">
  <a href="https://operator.qumine.io/"><img src="docs/assets/logo.png" width="112" height="112" alt="QuMine Operator home — a redstone lever on a copper control console"></a><br>
  <img src="docs/assets/wordmark.svg" width="294" alt="QuMine Operator">
</p>

<p align="center"><strong>Create, back up and restore Minecraft servers on Kubernetes.</strong></p>

<p align="center">
  <a href="https://operator.qumine.io/">Website</a> ·
  <a href="https://operator.qumine.io/docs/">Documentation</a> ·
  <a href="https://operator.qumine.io/docs/helm/">Helm</a> ·
  <a href="https://operator.qumine.io/docs/reference/">Reference</a> ·
  <a href="https://discord.gg/BaHJGws575">Discord</a> ·
  <a href="CONTRIBUTING.md">Contribute</a>
</p>

<p align="center">
  <a href="https://github.com/qumine/operator/actions/workflows/ci.yml"><img src="https://github.com/qumine/operator/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI on main"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27.5%2B-007d9c" alt="Go 1.27.5 or later"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-22863a" alt="Apache 2.0 license"></a>
</p>

## Quickstart

[**Create your first Minecraft server →**](https://operator.qumine.io/docs/)

Install the operator, choose a runtime catalog and join a Paper server on your local cluster. The world stays on a persistent volume when the server stops.

For a single world without a controller, see [QuMine Server](https://github.com/qumine/server#quickstart). Add [QuMine Gateway](https://github.com/qumine/gateway) for shared hostnames and wake-on-join.

## What can I do with Operator?

| I want to… | Guide |
| --- | --- |
| Choose a Minecraft version or mod loader | [Runtime catalogs](https://operator.qumine.io/docs/software/#flexible-java-catalogs) |
| Import a server ZIP or update a modpack | [Server packs](https://operator.qumine.io/docs/software/#server-zip-imports) · [Content upgrades](https://operator.qumine.io/docs/software/#content-upgrades) |
| Run a dedicated Bedrock world | [Native Bedrock](https://operator.qumine.io/docs/bedrock/#native-bedrock) |
| Find out why a server is waiting | [Lifecycle](https://operator.qumine.io/docs/lifecycle/) · [Installation progress](https://operator.qumine.io/docs/stats/#installation-progress) |
| Check players, tick performance and resource use | [Live stats](https://operator.qumine.io/docs/stats/) · [Player access](https://operator.qumine.io/docs/access/) |
| Back up a world or roll back an update | [Backups](https://operator.qumine.io/docs/restore/) · [Recovery](https://operator.qumine.io/docs/lifecycle/#versioned-recovery) |
| Let idle servers sleep and wake when players join | [Gateway integration](https://operator.qumine.io/docs/helm/#pair-with-qumine-gateway) |

[API](https://operator.qumine.io/docs/api/) · [Chart values](https://operator.qumine.io/docs/values/) · [Changelog](CHANGELOG.md) · [Security](SECURITY.md)
