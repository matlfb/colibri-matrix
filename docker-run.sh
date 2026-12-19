#!/bin/sh
set -e
cd /data
if [ ! -f /data/config.yaml ]; then
	/usr/bin/colibri-matrix -c /data/config.yaml -e
	sed -i \
		-e 's#script: ./sidecar/index.mjs#script: /opt/colibri-matrix/sidecar/index.mjs#' \
		-e 's#data_dir: ./colibri-data#data_dir: /data/colibri-data#' \
		/data/config.yaml
	echo "Wrote an example config to /data/config.yaml. Edit it, then:"
	echo "  docker run --rm -v \$PWD/data:/data colibri-matrix /usr/bin/colibri-matrix -c /data/config.yaml -g -r /data/registration.yaml"
	exit 0
fi
exec /usr/bin/colibri-matrix -c /data/config.yaml -r /data/registration.yaml
