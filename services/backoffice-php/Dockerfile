# build context = akar repo
FROM alpine:3.22
RUN apk add --no-cache php84 php84-fpm php84-curl php84-mbstring
WORKDIR /app
COPY services/backoffice-php/fpm.conf /etc/php84/php-fpm.conf
COPY services/backoffice-php/index.php ./
USER 1001
EXPOSE 9000
CMD ["php-fpm84", "-F"]
