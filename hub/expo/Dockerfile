ARG SANDBOX_VERSION=latest
FROM ghcr.io/blaxel-ai/sandbox:${SANDBOX_VERSION} AS sandbox-api

FROM node:24-alpine3.23

RUN apk update && apk add --no-cache \
  bash \
  curl \
  git \
  netcat-openbsd \
  && rm -rf /var/cache/apk/*

WORKDIR /blaxel

COPY --from=sandbox-api /sandbox-api /usr/local/bin/sandbox-api

RUN mkdir -p /blaxel/app

# Create Expo project with default template
RUN npx create-expo-app@latest /blaxel/app

WORKDIR /blaxel/app

# Install web dependencies and expo-asset for asset loading support
RUN npx expo install react-dom react-native-web expo-asset

ENV HOME=/blaxel
ENV PATH="/usr/local/bin:$PATH"

# Pre-warm Metro bundler cache by starting the dev server briefly
COPY /hub/expo/warm-metro-cache.sh /warm-metro-cache.sh
RUN sh /warm-metro-cache.sh

COPY /hub/expo/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

EXPOSE 8081

ENTRYPOINT ["/entrypoint.sh"]
