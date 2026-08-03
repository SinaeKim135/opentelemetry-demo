# Checkout Service

This service provides checkout services for the application.

## Configuration

Outbound HTTP calls to the shipping and email services are retried on network
errors and `5xx` responses. Two optional environment variables tune this:

| Variable | Default | Description |
| --- | --- | --- |
| `CHECKOUT_RETRY_MAX_ATTEMPTS` | `3` | Total attempts per call, including the first |
| `CHECKOUT_RETRY_BASE_DELAY_MS` | `100` | Base backoff delay; doubles per attempt, jittered, capped at 2s |

Setting `CHECKOUT_RETRY_MAX_ATTEMPTS=1` disables retries. Each retry emits a
span event and increments the `demo.checkout.retry.attempts` counter.

## Local Build

To build the service binary, run:

```sh
go build -o /go/bin/checkout/
```

## Docker Build

From the root directory, run:

```sh
docker compose build checkout
```

## Regenerate protos

To build the protos, run from the root directory:

```sh
make docker-generate-protobuf
```

## Generate feature flag types

To regenerate the typed feature flag accessors from `flags.json`, run from the
service directory:

```sh
go generate ./...
```

This uses the [OpenFeature CLI](https://github.com/open-feature/cli) to
produce `flags/flags_gen.go`.

## Bump dependencies

To bump all dependencies run:

```sh
go get -u -t ./...
go mod tidy
```
