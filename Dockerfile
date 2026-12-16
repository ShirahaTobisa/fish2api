# 服务器版:API + 面板 + 无头 Chromium。
# 登录仍在本地电脑完成,token 推送/粘贴过来;容器里的 chromium 专门用来收割
# 网页合成(POST /task)每次要求的 reCAPTCHA 人机验证 token,所以服务器也能出声。
FROM golang:1.26.1-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /fish2api .

FROM alpine:3.21
# chromium + xvfb + tini:
#   - tini 作为 PID 1 自动回收退出的 Chromium 子进程,杜绝 <defunct> 僵尸进程堆积;
#   - Xvfb 提供 1920x1080 虚拟桌面以真有头模式运行常驻收割页,大幅提升 reCAPTCHA Enterprise 信任分并消除冷启动失败。
RUN apk add --no-cache ca-certificates tzdata chromium tini xvfb && \
    printf '#!/bin/sh\nrm -f /tmp/.X99-lock /tmp/.X11-unix/X99\nXvfb :99 -screen 0 1920x1080x24 -ac -nolisten tcp >/dev/null 2>&1 &\nexport DISPLAY=:99\nsleep 0.3\nexec fish2api "$@"\n' > /usr/local/bin/entrypoint.sh && \
    chmod +x /usr/local/bin/entrypoint.sh
COPY --from=build /fish2api /usr/local/bin/fish2api
ENV HOST=0.0.0.0 PORT=8765 ACCOUNTS_FILE=/data/accounts.json DISABLE_LOGIN=1 DISPLAY=:99
WORKDIR /data
EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s CMD wget -qO- http://127.0.0.1:8765/health >/dev/null || exit 1
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/entrypoint.sh"]
