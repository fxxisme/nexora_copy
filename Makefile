.PHONY: build run test web package-deps package package-web docker

build:
	go build -o bin/nexora ./cmd/server

run:
	go run ./cmd/server

test:
	go test ./...

web:
	cd web && npm ci && npm run build
	rm -rf web_dist && cp -R web/out web_dist

package-deps:
	bash scripts/prepare_curl_impersonate.sh

package:
	scripts/package_release.sh

package-web:
	scripts/package_release.sh --web

docker:
	docker build -t nexora .
