# docker-mirror

[![build](https://github.com/seatgeek/docker-mirror/actions/workflows/build.yml/badge.svg)](https://github.com/seatgeek/docker-mirror/actions/workflows/build.yml)

This project will copy public DockerHub, Quay or GCR repositories to a private registry.

<!-- TOC -->

- [docker-mirror](#docker-mirror)
  - [Install / Building](#install--building)
  - [Using](#using)
    - [Adding new mirror repository](#adding-new-mirror-repository)
    - [Updating / resync an existing repository](#updating--resync-an-existing-repository)
    - [Update all repositories](#update-all-repositories)
  - [Upgrading](#upgrading)
  - [Example config.yaml](#example-configyaml)
  - [Environment Variables](#environment-variables)
  - [Docker image](#docker-image)

<!-- /TOC -->

## Install / Building

- make sure you got Go 1.27 or newer
  - OSX: `brew install go`
- clone this repository to `$HOME/src/github.com/seatgeek/docker-mirror`
- change your working directory to `$HOME/go/src/github.com/seatgeek/docker-mirror`
- run `go install` to build and install the `docker-mirror` binary into your `$HOME/go/bin/` directory
  - alternative: `go build` to build the binary and put it in the current working directory

## Using

`docker-mirror` copies images directly from the source registry to the target registry. A running Docker daemon is not required.

- Multi-architecture tags (manifest lists / OCI image indexes) are mirrored with all of their architectures, and keep the same digest as the source.
  With a `platforms` filter, only the listed platforms are copied (see [Configuration File](#configuration-file)); the target then gets a new, filtered index with its own digest.
- Single-architecture tags are copied as they are, also when a `platforms` filter is set.
- Tags that are already up to date in the target registry are skipped, and logged as `Target already up to date (digest …), skipping`.
  Without a `platforms` filter, this is decided by comparing the source and target digests with `HEAD` requests, which don't count against the Docker Hub pull rate limits.
  With a `platforms` filter, the source index manifest is fetched (one pull) to compute the digest of the filtered index, but none of the per-platform manifests or layers are fetched.
  If the source registry doesn't support `HEAD`, the tag manifest is fetched instead.

The target registry credentials are read from your Docker configuration (`~/.docker/config.json`, including any configured `credsStore` / `credHelpers` credential helper such as `osxkeychain`), so you need to `docker login` to `ECR` first.
- To login to ECR private registries: \
`aws ecr get-login-password --region us-east-1 | docker login -u AWS --password-stdin ACCOUNT_ID.dkr.REGION.amazonaws.com`
- To login to ECR public registries: \
`aws ecr-public get-login-password --region us-east-1 | docker login --username AWS --password-stdin public.ecr.aws/YOUR_ECR_PUBLIC_SUFFIX` \
  Note that the region must be `us-east-1` for ECR public registry authentication.
  
_See [AWS ECR documentation](https://docs.aws.amazon.com/ecr/index.html) for more details_

Because there is no Docker daemon involved, settings configured on the daemon no longer apply:

- `insecure-registries` in `daemon.json`
- per-registry TLS certificates in `/etc/docker/certs.d`
- `registry-mirrors` in `daemon.json`
- a proxy configured only on the Docker daemon (for example through its systemd unit)

To use a proxy, set the `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` environment variables for the `docker-mirror` process itself.

Copying a multi-architecture tag fetches every child manifest it copies from the source registry, roughly one fetch per manifest in the index, attestation manifests included. A single tag can therefore count as several pulls against the Docker Hub pull rate limits. Set `DOCKERHUB_USER` and `DOCKERHUB_PASSWORD` to get the higher limits of an authenticated account.

`docker-mirror` will automatically create the ECR repository on demand, so you do not need to login and do any UI operations in the AWS Console.

`docker-mirror` will look for your AWS credentials in all the default locations (`env`, `~/.aws/` and so forth like normal AWS tools do)

### Configuration File

There are several configuration options you can use in your `config.yaml` below. Please see the `config.yaml` file in the repository for a full example.

- `ignore_tag:` This option sets tags that can be ignored on pulls. (i.e. `ignore_tag: - "*-alpine"`)

- `match_tag:` This option sets the tags that you want to match on for pulls. (i.e. `match_tag: - "3*"`)

- `max_tag_age:` This option sets the max tag age you wish to pull from. (i.e. `max_tag_age: 4w`)

- `name:` This option sets the name of your repository. (i.e. `name: elasticsearch`)

- `host:` This options sets where do you want to mirror repositories from. Accepted values include `hub.docker.com`, `quay.io` and `gcr.io`. If not set, images will be pulled from Docker Hub.

- `private_registry:` This option allows you to set a private Docker registry prefix for docker pulls. It will prefix any of your `name:` options with the `private_registry` name and a slash to allow you to customize where your images are being pulled through. This is particularly useful if you use a proxy to dockerhub. i.e. (`private_registry: "private-registry-name"`)

- `platforms:` This option limits which platforms of a multi-architecture tag are copied, in `os/arch[/variant][:osversion]` form. (i.e. `platforms: ["linux/amd64", "linux/arm64"]` or `windows/amd64:10.0.17763.1234`)
  - It can be set at the top level, as the default for all repositories, or per repository. A repository that sets `platforms` uses its own list instead of the top-level one. A repository with `platforms: []` copies all platforms, even when a top-level `platforms` is set. A repository without a `platforms` key uses the top-level value, and when that is also unset or empty, all platforms are copied.
  - A platform without a variant or OS version matches any variant or OS version, so `linux/arm` matches `linux/arm/v7`. A platform with a variant only matches that exact variant, so `linux/arm/v7` doesn't match `linux/arm/v6`.
  - An `arm64` manifest without a variant in the source index is treated as `arm64/v8`, the way containerd does. So `linux/arm64/v8` matches it, and `linux/arm64` matches any `arm64` variant.
  - Attestation manifests (provenance / SBOM) are kept only for the platforms that are copied. Nested indexes and manifests without a platform are copied unchanged, and a warning with the digest is logged for each manifest without a platform.
  - Tags whose index has none of the listed platforms fail to mirror, also when it has nested indexes or manifests without a platform, as those don't count as a match. The error lists the available platforms, plus the number of nested indexes and manifests without a platform.
  - Single-architecture tags are always copied as they are.
  - Invalid values stop `docker-mirror` at startup.

- `copy_timeout:` Top-level option that sets the deadline for copying a single tag. A tag copy that takes longer is aborted, logged as failed, and the next tag is processed. Defaults to `30m`. (i.e. `copy_timeout: 1h`)

- `cleanup:` Deprecated, has no effect. Images are copied registry to registry and nothing is stored locally, so there is nothing to clean up. A warning is logged at startup when it is set to `true`.

### Adding new mirror repository

- add the new repository to the `config.yaml` file
  - TIP: omit the `max_tag_age` for the initial sync to mirror all historic tags (`match_tag` is fine to use in all cases)
- run `PREFIX=${reopsitory_name} docker-mirror` to trigger a sync for the specific new repository (you probably don't want to sync all the existing repositories)
- add the `max_tag_age` filter to the newly added repository so future syns won't cosider all historic tags

### Updating / resync an existing repository

- run `PREFIX=${reopsitory_name} docker-mirror` to trigger a sync for the specific repository
  - TIP: Consider if the tags you want to sync fits within the `max_tag_age` and other filters

### Update all repositories

- run `docker-mirror` and wait (for a while)

## Upgrading

Earlier versions pulled images through the Docker daemon, which only kept the image for the daemon's own architecture. Tags mirrored by those versions are single-architecture images in the target registry.

This version copies multi-architecture tags as a whole. On the next sync, those tags are re-pushed as multi-architecture image indexes with a new digest, and the extra architectures use more storage in the target registry. Set `platforms` (top level or per repository) to copy only the architectures you run and limit that storage growth.

ECR repositories with immutable tags reject pushes for tags that already exist, so those tags fail to mirror. To fix this, delete the existing tags from the repository or switch the repository to mutable tags.

Filtered indexes (tags mirrored with a `platforms` filter that drops some platforms) are rebuilt by go-containerregistry. A future `docker-mirror` release that upgrades that library could serialize them differently, which changes their digest once, and the filtered tags are then re-pushed on the next sync. ECR repositories with immutable tags reject those pushes, in the same way as above.

## Example config.yaml

```yml
---
target:
  # where to copy images to
  # Below is an example of the ECR private registry.
  # To mirror repositories to a ECR public registry, replace this value with public.ecr.aws/YOUR_ECR_PUBLIC_ALIAS
  registry: ACCOUNT_ID.dkr.REGION.amazonaws.com

  # (optional) prefix all repositories with this name
  # ACCOUNT_ID.dkr.REGION.amazonaws.com/hub/jippi/hashi-ui
  prefix: "hub/"

# (optional) deadline for copying a single tag, defaults to 30m
copy_timeout: 30m

# (optional) platforms to copy from multi-architecture tags, defaults to all platforms
# used by every repository that doesn't set its own `platforms`
platforms:
  - linux/amd64
  - linux/arm64 # also matches linux/arm64/v8

# what repositories to copy
repositories:
    # will automatically know it's a "library" repository in dockerhub
  - name: elasticsearch
    match_tag: # tags to match, can be specific or glob pattern
      - "5.6.8" # specific tag match
      - "6.*"   # glob patterns will match
    ignore_tag: # tags to never match on (even if its matched by `tag`)
      - "*-alpine" # support both glob or specific strings

  - name: yotpo/resec
    host: hub.docker.com # mirror the repository from Docker Hub
    max_tag_age: 8w # only import tags that are 8w or less old

  - name: jippi/hashi-ui
    max_tags: 10 # only copy the 10 latest tags
    match_tag:
      - "v*"
        
  - name: kubebuilder/kube-rbac-proxy
    host: gcr.io # mirror the repository from Google Container Registry 
    platforms: # overrides the top-level `platforms` for this repository
      - linux/amd64

  - name: jippi/go-metadataproxy # import all tags
```

## Environment Variables

Environment Variable  |  Default       | Description
----------------------| ---------------| -------------------------------------------------
CONFIG_FILE           | config.yaml    | config file to use
DOCKERHUB_USER        | unset          | optional user to authenticate to docker hub with. Also sent to the `private_registry` when one is set for a Docker Hub repository. When unset, credentials come from the Docker keychain (`~/.docker/config.json`), or anonymous access
DOCKERHUB_PASSWORD    | unset          | optional password to authenticate to docker hub with. Also sent to the `private_registry` when one is set for a Docker Hub repository. When unset, credentials come from the Docker keychain (`~/.docker/config.json`), or anonymous access
LOG_LEVEL             | unset          | optional control the log level output
PREFIX                | unset          | optional only mirror images that match the defined prefix
HTTPS_PROXY / HTTP_PROXY / NO_PROXY | unset | optional proxy settings for all registry and API requests

## Docker image

The image built from the `Dockerfile` contains only the `docker-mirror` binary, no Docker CLI and no credential helpers. To give it registry credentials:

- mount your Docker config into the container, for example `-v ~/.docker/config.json:/root/.docker/config.json:ro`, or mount a directory and point `DOCKER_CONFIG` at it (`-v ~/.docker:/docker-config:ro -e DOCKER_CONFIG=/docker-config`)
- if that config uses a `credsStore` or `credHelpers` entry (for example `docker-credential-ecr-login`), the matching `docker-credential-*` binary must be on the `PATH` inside the container, so you need to build an image that includes it
- AWS credentials for creating ECR repositories are read the usual way, for example from `AWS_*` environment variables or a mounted `~/.aws`
