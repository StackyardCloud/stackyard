FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/end-user-messaging ./examples/aws/end-user-messaging

CMD ["/usr/local/bin/end-user-messaging"]
