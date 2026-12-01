FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/voice-id ./examples/aws/voice-id

CMD ["/usr/local/bin/voice-id"]
