gen:
	./virtax/gen.sh

check:
	go build ./... && go vet ./... && go test ./...

.PHONY: gen check
