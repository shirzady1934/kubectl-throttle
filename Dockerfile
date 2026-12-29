# SPDX-License-Identifier: GPL-3.0-or-later
#
# The probe image: scratch plus one static binary. The admission policy pins
# its digest, command and security context.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /probe ./cmd/probe

FROM scratch
COPY --from=build /probe /probe
ENTRYPOINT ["/probe"]
