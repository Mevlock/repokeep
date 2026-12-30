FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod *.go *.html ./
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /repokeep .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates git git-lfs tzdata
COPY --from=build /repokeep /usr/local/bin/repokeep
ENV HOME=/tmp
EXPOSE 8080
USER 1000:1000
ENTRYPOINT ["repokeep"]
