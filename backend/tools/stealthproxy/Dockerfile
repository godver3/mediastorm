# Standalone build of the stealth proxy on .NET 10 / Alpine 3.24 — the same
# runtime + OpenSSL family (libssl3 3.5.x) Prowlarr ships. That shared stack is
# what makes the outbound TLS ClientHello (JA3/JA4) and HTTP/2 SETTINGS match
# Prowlarr/Radarr automatically; this binary only matches headers and query
# shape.
#
# This image is for local testing and as a reference. In production the proxy
# ships inside the standard mediastorm image (built by backend/Dockerfile), not
# as a separate container — see README.md ("Packaging"). The crucial detail: the
# proxy must run against OpenSSL 3.5.x. mediastorm's own image is
# debian:bookworm-slim (OpenSSL 3.0.x), so the image bundles 3.5.x libs for the
# proxy and mediastorm loads them only for that process via LD_LIBRARY_PATH.
FROM mcr.microsoft.com/dotnet/sdk:10.0-alpine AS build
WORKDIR /src
COPY fpproxy.csproj .
RUN dotnet restore
COPY Program.cs .
RUN dotnet publish -c Release -o /out

FROM mcr.microsoft.com/dotnet/runtime:10.0-alpine
# Verified: libssl3 3.5.x on Alpine 3.24 produces a ClientHello byte-identical
# to Prowlarr 3.1.0.5799's. If a future base image bumps the TLS stack and the
# JA4 drifts, pin this FROM to an Alpine 3.24 / .NET 10 digest.
WORKDIR /app
COPY --from=build /out/ ./
# Bind to localhost by default; override to http://+:8191/ for a test container
# that must be reachable from the host.
ENV FP_LISTEN="http://127.0.0.1:8191/"
EXPOSE 8191
ENTRYPOINT ["dotnet", "/app/fpproxy.dll"]
