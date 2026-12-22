TEST?=$$(go list ./... | grep -v 'vendor')
HOSTNAME=registry.terraform.io
NAMESPACE=cockroachdb
NAME=cockroach
BINARY=terraform-provider-${NAME}
VERSION=1.15.2
OS := $(shell uname | tr A-Z a-z)
ARCH := $(shell uname -m | sed 's/x86_64/amd64/')
OS_ARCH := $(OS)_$(ARCH)

default: install

build:
	go build -o ${BINARY}

# Generate Terraform Provider docs.
generate:
	go generate

update-sdk:
	go get github.com/cockroachdb/cockroach-cloud-sdk-go/v12
	go generate ./mock

release:
	GOOS=darwin GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_darwin_amd64
	GOOS=freebsd GOARCH=386 go build -o ./bin/${BINARY}_${VERSION}_freebsd_386
	GOOS=freebsd GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_freebsd_amd64
	GOOS=freebsd GOARCH=arm go build -o ./bin/${BINARY}_${VERSION}_freebsd_arm
	GOOS=linux GOARCH=386 go build -o ./bin/${BINARY}_${VERSION}_linux_386
	GOOS=linux GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_linux_amd64
	GOOS=linux GOARCH=arm go build -o ./bin/${BINARY}_${VERSION}_linux_arm
	GOOS=openbsd GOARCH=386 go build -o ./bin/${BINARY}_${VERSION}_openbsd_386
	GOOS=openbsd GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_openbsd_amd64
	GOOS=solaris GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_solaris_amd64
	GOOS=windows GOARCH=386 go build -o ./bin/${BINARY}_${VERSION}_windows_386
	GOOS=windows GOARCH=amd64 go build -o ./bin/${BINARY}_${VERSION}_windows_amd64

# Use this to install a development binary to your local machine, in the TF
# provider cache. Note that if this directory is present, using an "official"
# version of the provider is disabled. Use "make clean" to reset.
install: build
	mkdir -p ~/.terraform.d/plugins/${HOSTNAME}/${NAMESPACE}/${NAME}/${VERSION}/${OS_ARCH}
	mv ${BINARY} ~/.terraform.d/plugins/${HOSTNAME}/${NAMESPACE}/${NAME}/${VERSION}/${OS_ARCH}

clean:
	rm -rf ~/.terraform.d/plugins/${HOSTNAME}/${NAMESPACE}/${NAME}/
	go clean -testcache -i -x

test:
	go test ./... -v $(TESTARGS) -timeout 30m

# Run acceptance tests against the live API. This creates real resources and
# needs COCKROACH_API_KEY.
testacc:
	COCKROACH_TEST_RECORDING=live TF_ACC=1 go test ./... -v $(TESTARGS) -timeout 120m -parallel 100

# Record acceptance tests against the live API into
# internal/provider/testdata/recordings. Select tests with a -run regex, for
# example RUN='^(TestAccFoo|TestAccBar)$'.
go-test-record:
	@test -n '$(value RUN)' || (echo "usage: make go-test-record RUN='^TestAccFoo$$'" && exit 1)
	COCKROACH_TEST_RECORDING=record TF_ACC=1 go test ./internal/provider -v -run '$(value RUN)' $(TESTARGS) -timeout 180m
	$(MAKE) reuse-recorded-counts

# Put back the poll counts the committed recordings already had, wherever that
# changes neither the replay result nor the lines replay covers. go-test-record
# runs this; run it by hand if a record run failed partway through.
reuse-recorded-counts:
	go run ./tools/reusecounts

# Same as go-test-record, but writes the hostnames, timestamps and versions the
# server returned instead of keeping the ones already in the recording. Use it
# for the yearly refresh described in DEVELOPMENT.md.
go-test-record-fresh:
	@test -n '$(value RUN)' || (echo "usage: make go-test-record-fresh RUN='^TestAccFoo$$'" && exit 1)
	COCKROACH_TEST_RECORDING_FRESH=1 $(MAKE) go-test-record RUN='$(value RUN)'

# Replay recorded acceptance tests without calling the API, which is also what
# `make test` does. Tests listed in pendingRecordings are skipped until they are
# recorded. RUN optionally narrows the tests.
testreplay:
	COCKROACH_TEST_RECORDING=replay go test ./internal/provider -v -run '$(or $(value RUN),^TestAcc)' $(TESTARGS) -timeout 30m

cleanup-test-clusters:
	bash scripts/cleanup-test-clusters.sh

# Run the shell tests under scripts/. These use a stub curl and make no API
# calls.
test-scripts:
	bash scripts/cleanup-test-clusters_test.sh
