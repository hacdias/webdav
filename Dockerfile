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

# Owned by the user, so a new named volume is writable.
RUN mkdir /data && chown 1000:1000 /data

USER 1000:1000
WORKDIR /data

# Reachable from outside the container. Overrides address in the config.
ENV WD_ADDRESS=0.0.0.0

EXPOSE 6065

HEALTHCHECK CMD [ "wget", "-q", "--spider", "http://127.0.0.1:6065/__webdav__/health" ]

ENTRYPOINT [ "webdav" ]

# A missing config stops the server, instead of starting it without users.
CMD [ "-c", "/etc/webdav/config.yml" ]
