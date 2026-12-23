# build context = akar repo
FROM node:24-alpine
ENV NODE_ENV=production
WORKDIR /app
COPY services/bff-node/package*.json ./
RUN npm ci --silent && npm cache clean --force >/dev/null 2>&1
COPY services/bff-node/*.js ./
USER 1001
EXPOSE 3000
CMD ["node", "server.js"]
