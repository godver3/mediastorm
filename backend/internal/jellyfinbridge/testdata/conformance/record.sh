#!/usr/bin/env bash
# Re-records the Jellyfin conformance fixtures from a throwaway Jellyfin server.
#
#   ./record.sh            set up, record, tear down (the usual run)
#   ./record.sh up         only start the server (keeps it for experiments)
#   ./record.sh record     record against a server started with "up"
#   ./record.sh down       remove everything "up" created
#
# Everything runs in Docker: a private, internal (offline) network, three
# volumes and the jellyfin container, all prefixed "conf-". The recorder
# (record.go) runs in a golang container on the same network and writes the
# fixtures next to this script. Nothing is published on a host port.
set -euo pipefail
export MSYS_NO_PATHCONV=1

JELLYFIN_IMAGE="${JELLYFIN_IMAGE:-jellyfin/jellyfin:12.4.20261026-211555}"
GO_IMAGE="${GO_IMAGE:-golang:1.26.12-bookworm}"
NET=conf-net
SERVER=conf-jellyfin
VOLUMES=(conf-jf-config conf-jf-cache conf-jf-media)

here="$(cd "$(dirname "$0")" && pwd)"
backend="$(cd "$here/../../../.." && pwd)"
# Docker Desktop on Windows wants C:/... paths, not /c/...
if command -v cygpath >/dev/null 2>&1; then
	backend="$(cygpath -m "$backend")"
fi
# The throwaway admin password lives only in this run's environment (and in
# the throwaway server); "up" and "record" share it through conf-jf-config.
secret_file=/config/conformance-admin-secret

# make_media writes a tiny library with the image's own FFmpeg: a movie with
# two audio tracks, an embedded and an external subtitle, chapters, NFO and
# artwork; a series with one season and two episodes.
make_media() {
	docker run --rm --network none -v conf-jf-media:/media --entrypoint /bin/sh "$JELLYFIN_IMAGE" -c '
set -e
FF=/usr/lib/jellyfin-ffmpeg/ffmpeg
cd /tmp
printf "1\n00:00:01,000 --> 00:00:04,000\nHello\n\n2\n00:00:05,000 --> 00:00:08,000\nWorld\n" > sub.srt
printf ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=5000\ntitle=Opening\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=5000\nEND=10000\ntitle=Ending\n" > chapters.txt
video() {
	$FF -hide_banner -loglevel error -y \
		-f lavfi -i testsrc2=size=320x180:rate=24:duration=10 \
		-f lavfi -i sine=frequency=440:duration=10 \
		-f lavfi -i sine=frequency=660:duration=10 \
		-i sub.srt -i chapters.txt \
		-map 0:v -map 1:a -map 2:a -map 3:s -map_chapters 4 \
		-c:v libx264 -preset veryfast -profile:v high -pix_fmt yuv420p \
		-c:a aac -b:a 64k -ac:a:0 2 -ac:a:1 6 -c:s srt \
		-metadata:s:a:0 language=eng -metadata:s:a:0 title="English Stereo" \
		-metadata:s:a:1 language=ger -metadata:s:a:1 title="Deutsch 5.1" \
		-metadata:s:s:0 language=eng -disposition:a:0 default -disposition:a:1 0 \
		"$1"
}
image() { $FF -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=$2:duration=1" -frames:v 1 "$1"; }

m="/media/movies/Conformance Movie (2020)"
mkdir -p "$m"
video "$m/Conformance Movie (2020).mkv"
cp sub.srt "$m/Conformance Movie (2020).de.srt"
image "$m/poster.jpg" 200x300
image "$m/fanart.jpg" 640x360
cat > "$m/Conformance Movie (2020).nfo" <<EOF
<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>Conformance Movie</title>
  <originaltitle>Conformance Movie</originaltitle>
  <year>2020</year>
  <premiered>2020-05-01</premiered>
  <plot>A short generated test movie.</plot>
  <tagline>Ten seconds of colour bars.</tagline>
  <mpaa>PG-13</mpaa>
  <rating>7.5</rating>
  <criticrating>80</criticrating>
  <genre>Drama</genre>
  <genre>Comedy</genre>
  <studio>Conformance Studio</studio>
  <country>Germany</country>
  <director>Dora Director</director>
  <credits>Walt Writer</credits>
  <actor><name>Alice Actor</name><role>Herself</role><order>0</order></actor>
  <uniqueid type="tmdb" default="true">603</uniqueid>
  <uniqueid type="imdb">tt0133093</uniqueid>
</movie>
EOF

s="/media/shows/Conformance Show (2021)"
mkdir -p "$s/Season 01"
image "$s/poster.jpg" 200x300
image "$s/fanart.jpg" 640x360
cat > "$s/tvshow.nfo" <<EOF
<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<tvshow>
  <title>Conformance Show</title>
  <year>2021</year>
  <premiered>2021-01-01</premiered>
  <plot>A short generated test series.</plot>
  <mpaa>TV-14</mpaa>
  <rating>8.1</rating>
  <status>Continuing</status>
  <genre>Drama</genre>
  <studio>Conformance Network</studio>
  <actor><name>Alice Actor</name><role>Detective</role><order>0</order></actor>
  <uniqueid type="tmdb" default="true">1399</uniqueid>
  <uniqueid type="tvdb">121361</uniqueid>
</tvshow>
EOF
for n in 1 2; do
	e="$s/Season 01/Conformance Show S01E0$n"
	video "$e.mkv"
	cat > "$e.nfo" <<EOF
<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<episodedetails>
  <title>Episode $n</title>
  <season>1</season>
  <episode>$n</episode>
  <aired>2021-01-0$n</aired>
  <plot>Episode $n of the generated series.</plot>
</episodedetails>
EOF
done
chmod -R a+rX /media
'
}

up() {
	docker network create --internal "$NET" >/dev/null
	for v in "${VOLUMES[@]}"; do docker volume create "$v" >/dev/null; done
	make_media
	docker run -d --name "$SERVER" --hostname "$SERVER" --network "$NET" \
		-v conf-jf-config:/config -v conf-jf-cache:/cache -v conf-jf-media:/media:ro \
		"$JELLYFIN_IMAGE" >/dev/null
	# A random admin password for the throwaway server, kept in its config volume.
	docker exec "$SERVER" sh -c "head -c 18 /dev/urandom | base64 > $secret_file"
	echo "started $SERVER ($JELLYFIN_IMAGE)"
}

record() {
	local secret
	secret="$(docker exec "$SERVER" cat "$secret_file")"
	docker run --rm --network "$NET" \
		-e CONF_ADMIN_PASSWORD="$secret" \
		-v "$backend:/src:ro" -v "$backend/internal/jellyfinbridge/testdata/conformance:/out" \
		-v ms-gomod:/go/pkg/mod -v ms-gocache-bookworm:/root/.cache/go-build \
		-e GOPROXY=off -e GOFLAGS=-mod=readonly \
		"$GO_IMAGE" sh -c 'cd /src && go run ./internal/jellyfinbridge/testdata/conformance/record.go -server http://conf-jellyfin:8096 -out /out'
}

down() {
	docker rm -f -v "$SERVER" >/dev/null 2>&1 || true
	for v in "${VOLUMES[@]}"; do docker volume rm "$v" >/dev/null 2>&1 || true; done
	docker network rm "$NET" >/dev/null 2>&1 || true
	echo "removed $SERVER, ${VOLUMES[*]} and $NET"
}

case "${1:-all}" in
up) up ;;
record) record ;;
down) down ;;
all)
	trap down EXIT
	up
	record
	;;
*)
	echo "usage: $0 [all|up|record|down]" >&2
	exit 2
	;;
esac
