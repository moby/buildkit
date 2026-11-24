---
title: InvalidDefinitionDescription
description: >-
  Comment for build stage or argument should follow the format: `# <arg/stage name> <description>`.
aliases:
  - /go/dockerfile/rule/invalid-definition-description/
---

> [!NOTE]
> This check is experimental and is not enabled by default. To enable it, see
> [Experimental checks](https://docs.docker.com/go/build-checks-experimental/).

## Output

```text
Comment for build stage or argument should follow the format: `# <arg/stage name> <description>`.
```

## Description

The [`--call=outline`](https://docs.docker.com/reference/cli/docker/buildx/build/#call-outline)
and [`--call=targets`](https://docs.docker.com/reference/cli/docker/buildx/build/#call-targets)
flags for the `docker build` command print descriptions for build targets and
arguments. Descriptions are extracted from
[Dockerfile comment blocks](https://docs.docker.com/reference/cli/docker/buildx/build/#descriptions)
that immediately precede a `FROM` or `ARG` instruction, without intervening
blank lines. The first comment line that begins with the name of the build
stage or argument followed by a space is used as the description.
For example:

```dockerfile
# build-cli builds the CLI binary
FROM alpine AS build-cli
# VERSION controls the version of the program
ARG VERSION=1
```

Empty comment lines (`#`) separate paragraphs within a comment block.
Leading and trailing empty comment lines are ignored. Use a blank line
to separate comments that are not intended to describe the instruction.

## Examples

❌ Bad: A non-descriptive comment on the line preceding the `FROM` command.

```dockerfile
# a non-descriptive comment
FROM scratch AS base

# another non-descriptive comment
ARG VERSION=1
```

✅ Good: A description followed by additional paragraphs and annotations.

```dockerfile
# VERSION controls the version of the program
#
# Keep this version in sync with the release configuration.
#
# renovate: datasource=docker depName=example
ARG VERSION=1
```

✅ Good: Comments describing `ARG` keys and stages immediately proceeding the command.

```dockerfile
# base is a stage for compiling source
FROM scratch AS base
# VERSION This is the version number.
ARG VERSION=1
```

