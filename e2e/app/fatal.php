<?php
// Fails after the page has begun, which leaves the status at 200 while
// display_errors is on, unless DEMO_MODE is "fixed".
echo "<p>Your order</p>\n";
if (getenv('DEMO_MODE') !== 'fixed') {
    no_such_function();
}
echo "<p>Thank you</p>\n";
