# build context = akar repo
FROM python:3.13-slim
ENV PYTHONDONTWRITEBYTECODE=1
WORKDIR /app
COPY services/fraud-python/fraud.py ./
RUN python fraud.py --check
USER 1001
EXPOSE 8080
CMD ["python", "fraud.py"]
