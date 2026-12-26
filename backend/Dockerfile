FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/fjord-api ./cmd/api

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/fjord-api /fjord-api
# The commit the image was built from; /api/v1/health reports it.
ARG VERSION=dev
ENV FJORD_VERSION=$VERSION
EXPOSE 8080
ENTRYPOINT ["/fjord-api"]
