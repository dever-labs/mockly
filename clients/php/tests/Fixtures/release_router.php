<?php

// Router for `php -S`: serves a fake mockly release from the directory in RELEASE_DIR. A file
// named <path>.truncated instead of <path> is sent cut off: its whole length promised in
// Content-Length, half of it sent; one named <path>.redirect is a 302 to the Location it holds. Every request path is appended to RELEASE_DIR/requests.log.

declare(strict_types=1);

$dir = getenv('RELEASE_DIR');
$path = parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH);
file_put_contents("{$dir}/requests.log", "{$path}\n", FILE_APPEND);
$file = $dir . '/files' . $path;

if (is_file($file)) {
    header('Content-Length: ' . filesize($file));
    readfile($file);

    return true;
}
if (is_file("{$file}.redirect")) {
    header('Location: ' . trim(file_get_contents("{$file}.redirect")), true, 302);

    return true;
}
if (is_file("{$file}.truncated")) {
    $body = file_get_contents("{$file}.truncated");
    header('Content-Length: ' . strlen($body));
    echo substr($body, 0, intdiv(strlen($body), 2));

    return true;
}
http_response_code(404);
echo 'not found';

return true;
