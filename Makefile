# Lending Parser — основные команды разработки.

.PHONY: help build run test test-unit test-integration tidy lint clean docker-up docker-down docker-logs

help: ## Показать список команд
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

build: ## Скомпилировать бинарник в ./bin/parser
	@mkdir -p bin
	go build -trimpath -ldflags="-s -w" -o bin/parser ./cmd/parser

run: build ## Локальный запуск с config.yaml
	./bin/parser -config ./config.yaml

tidy: ## go mod tidy
	go mod tidy

test: test-unit ## Юнит-тесты

test-unit: ## Запуск всех юнит-тестов
	go test -race -count=1 ./internal/...

test-integration: ## Интеграционные тесты (требуют тегов и поднятого postgres)
	go test -race -count=1 -tags=integration ./tests/integration/...

test-cover: ## Покрытие тестами
	go test -race -count=1 -coverprofile=coverage.out ./internal/...
	go tool cover -func=coverage.out | tail -20

lint: ## go vet + gofmt
	go vet ./...
	@gofmt -l -d $$(find . -type f -name '*.go' -not -path './vendor/*') | tee /tmp/gofmt.out
	@test ! -s /tmp/gofmt.out

docker-up: ## docker compose up --build
	docker compose up --build -d

docker-down: ## docker compose down -v
	docker compose down -v

docker-logs: ## хвост логов парсера
	docker compose logs -f parser

clean: ## убрать артефакты сборки
	rm -rf bin coverage.out
