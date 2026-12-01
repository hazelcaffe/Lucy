FROM python:3.12-alpine
RUN adduser -D -u 1234 app
WORKDIR /srv
COPY server.py .
USER app
EXPOSE 8000
HEALTHCHECK --interval=3s CMD wget -qO- http://127.0.0.1:8000/health || exit 1
CMD ["python", "server.py"]
