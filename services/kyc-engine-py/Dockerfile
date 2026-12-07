FROM python:3.11-slim
RUN apt-get update && apt-get install -y libpq-dev gcc && apt-get clean && rm -rf /var/lib/apt/lists/*
ENV PYTHONDONTWRITEBYTECODE=1
ENV PYTHONUNBUFFERED=1
WORKDIR /app
COPY requirements.txt /app/
RUN pip install --no-cache-dir -r requirements.txt
COPY . /app/
EXPOSE 8797
CMD ["sh", "-c", "uvicorn main:app --host 0.0.0.0 --port ${PORT:-8797} --workers ${UVICORN_WORKERS:-4}"]
