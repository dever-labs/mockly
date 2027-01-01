#!/usr/bin/env php
<?php

// A stand-in for the mockly binary in the driver's unit tests: it records how
// it was started (arguments, config, the mockly.lock it found next to the
// config, MOCKLY_REGISTRY_TOKEN_* variables) to record.json beside this
// script, optionally writes a new mockly.lock (the content of write-lock
// beside this script) the way `mockly start` does when it resolves packs,
// and answers every HTTP request (unless a hang file is beside it) on the --api-port with 200 until killed.
// Each start appends its API port to attempts beside this script; with a port-conflicts file
// holding N, the first N starts fail the way mockly does when a port it was given is taken.
// With a log-requests file, it logs every request to stderr, as mockly logs request-time errors,
// and answers 500 if that write fails (where mockly would die of SIGPIPE).

declare(strict_types=1);

$here = __DIR__;
$args = array_slice($argv, 1);
$config = null;
$apiPort = null;
foreach ($args as $i => $a) {
    if ($a === '--config' || $a === '-c') {
        $config = $args[$i + 1];
    } elseif ($a === '--api-port') {
        $apiPort = (int) $args[$i + 1];
    }
}

$lock = dirname($config) . '/mockly.lock';
$tokens = [];
foreach (getenv() as $k => $v) {
    if (str_starts_with($k, 'MOCKLY_REGISTRY_TOKEN_')) {
        $tokens[$k] = $v;
    }
}
file_put_contents("{$here}/record.json", json_encode([
    'args' => $args,
    'config' => file_get_contents($config),
    'lock_before' => is_file($lock) ? file_get_contents($lock) : null,
    'token_env' => (object) $tokens,
]));

$previous = is_file("{$here}/attempts") ? count(preg_split('/\s+/', trim(file_get_contents("{$here}/attempts")), -1, PREG_SPLIT_NO_EMPTY)) : 0;
file_put_contents("{$here}/attempts", "{$apiPort}\n", FILE_APPEND);
if (is_file("{$here}/port-conflicts") && $previous < (int) trim(file_get_contents("{$here}/port-conflicts"))) {
    fwrite(STDERR, "Error: http mock server listen :{$apiPort} (listener default): listen tcp :{$apiPort}: bind: address already in use\n");
    exit(1);
}

if (is_file("{$here}/write-lock")) {
    file_put_contents($lock, file_get_contents("{$here}/write-lock"));
}
if (is_file("{$here}/fail")) {
    fwrite(STDERR, file_get_contents("{$here}/fail") . "\n");
    exit(1);
}
if (is_file("{$here}/hang")) {
    sleep(60); // never answers: exercises the startup timeout
}

$server = stream_socket_server("tcp://127.0.0.1:{$apiPort}", $errno, $errstr);
if ($server === false) {
    fwrite(STDERR, "listen: {$errstr}\n");
    exit(1);
}
while (true) {
    $conn = @stream_socket_accept($server, -1);
    if ($conn === false) {
        continue;
    }
    fread($conn, 8192);
    $status = '200 OK';
    if (is_file("{$here}/log-requests") && @fwrite(STDERR, "warn: a request-time error\n") === false) {
        $status = '500 Internal Server Error';
    }
    fwrite($conn, "HTTP/1.1 {$status}\r\nContent-Type: application/json\r\nContent-Length: 2\r\nConnection: close\r\n\r\n[]");
    fclose($conn);
}
