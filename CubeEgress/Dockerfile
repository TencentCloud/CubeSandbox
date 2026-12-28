FROM cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/openresty-tproxy:1.29.2.5

ARG CUBE_VERSION=0.0.0-dev
ARG CUBE_COMMIT=unknown
ARG CUBE_BUILD_TIME=unknown

# Prepend toolbox shim dir without dropping PATH inherited from openresty base.
ENV PATH="/usr/local/services/cubetoolbox/cube-shim/bin:${PATH}"

RUN apt update && \
	DEBIAN_FRONTEND=noninteractive apt install -y --no-install-recommends \
		bash \
		ca-certificates \
		curl \
		luarocks \
		openssl \
		tzdata

RUN luarocks install lua-resty-http
RUN luarocks install lua-resty-openssl

RUN mkdir -p /data/log/cube-egress /var/run/openresty /etc/cube/ca

RUN echo "{\"version\":\"${CUBE_VERSION}\",\"commit\":\"${CUBE_COMMIT}\",\"build_time\":\"${CUBE_BUILD_TIME}\"}" \
    > /etc/cube/version.json

RUN groupadd --system --gid 8049 cube-egress && \
	useradd --system --uid 8049 --gid cube-egress --no-create-home \
		--shell /usr/sbin/nologin cube-egress && \
	chown -R cube-egress:cube-egress /data/log/cube-egress

WORKDIR /usr/local/openresty/nginx/
COPY lua/ /usr/local/openresty/nginx/lua/
COPY nginx.conf /usr/local/openresty/nginx/conf/nginx.conf
COPY start.sh /usr/local/openresty/nginx/sbin/start.sh
RUN mkdir -p /usr/local/openresty/nginx/conf/includes && \
    : > /usr/local/openresty/nginx/conf/includes/metrics_server.inc

EXPOSE 8080 8443 9091

STOPSIGNAL SIGQUIT

USER root

ENTRYPOINT ["/usr/local/openresty/nginx/sbin/start.sh"]
