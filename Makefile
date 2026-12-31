BINARY := bin/suspender
PREFIX ?= $(HOME)/.local

.PHONY: build test vet install uninstall clean

build:
	go build -trimpath -o $(BINARY) .

test:
	go test -race ./...

vet:
	go vet ./...

install: build
	install -Dm755 $(BINARY) $(DESTDIR)$(PREFIX)/bin/suspender

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/suspender

clean:
	rm -rf bin
