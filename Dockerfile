# 静态二进制 + 零基础镜像：最终镜像约 10MB
FROM scratch

# HTTPS 访问 115 需要 CA 根证书
COPY ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt

# 时区（scratch 没有 tzdata，必须单独带进来）
COPY zoneinfo/Asia/Shanghai /usr/share/zoneinfo/Asia/Shanghai
ENV TZ=Asia/Shanghai

COPY gateway /gateway
EXPOSE 9527

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/gateway", "-healthcheck"]

ENTRYPOINT ["/gateway"]
