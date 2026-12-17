# SQLite 驱动以 CGO 内嵌，FTS5 / JSON 是编译期开关：所有 go 命令都必须带上 TAGS，
# 否则 store.Open 会拒绝启动（报 "SQLite was built without FTS5"）。
TAGS := sqlite_fts5,sqlite_json

govet:
	go vet -tags $(TAGS) ./... && go test -race -tags $(TAGS) ./...
