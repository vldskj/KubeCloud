FROM node:22-alpine AS build
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
# Empty base URL: the console calls the API on its own origin, and nginx proxies /api to the backend.
ENV VITE_API_BASE_URL=""
RUN npm run build

FROM nginx:1.30-alpine
# Fixes released since the image was made.
RUN apk upgrade --no-cache
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY nginx-console.conf /etc/nginx/fjord/console.conf
COPY nginx-tls.conf /etc/nginx/fjord/tls.conf
COPY nginx-tls.sh /docker-entrypoint.d/40-tls.sh
COPY --from=build /src/dist /usr/share/nginx/html
EXPOSE 80 443
