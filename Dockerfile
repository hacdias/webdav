FROM golang:1.26-alpine3.22 AS build

ARG VERSION="untracked"

WORKDIR /webdav/

COPY ./go.mod ./
COPY ./go.sum ./
RUN go mod download

COPY . /webdav/
RUN go build -o main -trimpath -ldflags="-s -w -X 'github.com/hacdias/webdav/v6/cmd.version=$VERSION'" .

FROM busybox:1.38-musl

COPY --from=build /webdav/main /bin/webdav

WORKDIR /data

EXPOSE 6065

HEALTHCHECK CMD [ "wget", "-q", "--spider", "http://127.0.0.1:6065/__webdav__/health" ]

ENTRYPOINT [ "webdav" ]
