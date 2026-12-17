.PHONY: clean build test desktop-ui desktop-test

GOBIN ?= $(shell go env GOPATH)/bin

clean:
	go clean ./...
	rm -f $(GOBIN)/*
	rm -rf desktop/ui/dist desktop/ui/node_modules

build:
	go install ./...

test:
	go test ./... -count=1
	go vet ./...
	cd desktop && go test -tags no_ui ./... -count=1
	cd desktop && go vet -tags no_ui ./...

# the desktop client's page, built into desktop/ui/dist. it needs npm, which
# nothing above does.
desktop-ui:
	npm --prefix desktop/ui install
	npm --prefix desktop/ui run build

# the client's own gate, with its page embedded.
desktop-test: desktop-ui
	npm --prefix desktop/ui run lint
	npm --prefix desktop/ui test
	cd desktop && go test ./... -count=1
	cd desktop && go vet ./...
