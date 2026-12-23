# build context = akar repo
FROM mcr.microsoft.com/dotnet/sdk:10.0 AS build
WORKDIR /src
COPY services/switch-dotnet/PaymentSwitch.csproj ./
RUN dotnet restore
COPY services/switch-dotnet/Program.cs ./
RUN dotnet publish --no-restore -c Release -o /out

FROM mcr.microsoft.com/dotnet/aspnet:10.0
WORKDIR /app
COPY --from=build /out ./
ENV DOTNET_EnableDiagnostics=0
USER 1001
EXPOSE 8080
ENTRYPOINT ["dotnet", "PaymentSwitch.dll"]
