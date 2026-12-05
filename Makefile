.PHONY: build image test lint test-envtest clean

build:
	mkdir -p bin
	go build -trimpath -o bin/rivergate-operator ./cmd/rivergate-operator

image:
	docker buildx build --load --build-context rivergate-sdk-go=../rivergate-sdk-go -t rivergate-operator:dev .

test:
	go test ./...

lint:
	go vet ./...

test-envtest:
	@test -n "$(KUBEBUILDER_ASSETS)" || { echo 'Set KUBEBUILDER_ASSETS to the envtest control-plane binaries directory'; exit 2; }
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" go test ./internal/controller -run TestReconcileWithAPIServerAndRecoverFromRivergateFailure -count=1

clean:
	rm -rf bin
