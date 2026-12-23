# build context = akar repo
FROM maven:3.9-eclipse-temurin-21 AS build
WORKDIR /src
COPY services/ledger-java/ ./
RUN mvn -B -q package

FROM eclipse-temurin:21-jre
COPY --from=build /src/target/lib /app/lib
COPY --from=build /src/target/ledger.jar /app/
USER 1001
EXPOSE 8080
ENTRYPOINT ["java", "-XX:MaxRAMPercentage=70", "-cp", "/app/ledger.jar:/app/lib/*", "id.arunika.ledger.Main"]
