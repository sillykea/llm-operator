FROM golang:1.26-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /llm-operator ./cmd/llm-operator

FROM gcr.io/distroless/static:nonroot
COPY --from=build /llm-operator /llm-operator
ENTRYPOINT ["/llm-operator"]
