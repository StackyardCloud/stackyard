FROM golang:1.25-alpine

WORKDIR /workspace
COPY . .

ENV STACKYARD_ENDPOINT=http://stackyard:4566

RUN go build -o /usr/local/bin/sagemaker-job-runtime ./examples/aws/sagemaker-job-runtime

CMD ["/usr/local/bin/sagemaker-job-runtime"]
